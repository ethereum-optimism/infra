package proxyd

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/ethereum-optimism/optimism/op-service/log"
)

// Everything in this file runs on the tap goroutine.

// Gap reasons. queue_full and sink are the contract's; internal (a record the
// tap failed to encode) and shutdown (records still queued when the shutdown
// deadline was reached) are additional keys of the same map.
const (
	tapReasonQueueFull = "queue_full"
	tapReasonSink      = "sink"
	tapReasonInternal  = "internal"
	tapReasonShutdown  = "shutdown"
)

// tapGap is a contiguous range of sequence numbers that will never be
// delivered.
type tapGap struct {
	first, last uint64
	fromNs      int64
	toNs        int64
	reasons     map[string]uint64
}

func (g *tapGap) count() uint64 { return g.last - g.first + 1 }

func (g *tapGap) merge(o tapGap) {
	if o.first < g.first {
		g.first = o.first
	}
	if o.last > g.last {
		g.last = o.last
	}
	if o.fromNs != 0 && (g.fromNs == 0 || o.fromNs < g.fromNs) {
		g.fromNs = o.fromNs
	}
	if o.toNs > g.toNs {
		g.toNs = o.toNs
	}
	if g.reasons == nil {
		g.reasons = make(map[string]uint64, len(o.reasons))
	}
	for k, v := range o.reasons {
		g.reasons[k] += v
	}
}

type tapBatch struct {
	buf      bytes.Buffer
	n        int
	firstSeq uint64
	lastSeq  uint64
	firstNs  int64
	lastNs   int64
	openedAt time.Time
	// gaps are the gap records this batch carries. If the batch is lost, the
	// ranges they describe are folded into the new gap.
	gaps []tapGap
}

func (b *tapBatch) reset() {
	b.buf.Reset()
	b.n, b.firstSeq, b.lastSeq, b.firstNs, b.lastNs = 0, 0, 0, 0, 0
	b.openedAt = time.Time{}
	b.gaps = b.gaps[:0]
}

type tapSinkState struct {
	nextSeq  uint64
	batch    tapBatch
	pending  []tapGap // sorted by first, non-adjacent
	lastSend time.Time
	scratch  bytes.Buffer
	enc      *json.Encoder
	gz       *gzip.Writer
	gzBuf    bytes.Buffer
	// hardDeadline, when set, bounds every send (shutdown).
	hardDeadline time.Time
}

func (t *Tap) run() {
	defer close(t.doneCh)
	s := &t.sink
	s.nextSeq = 1
	s.enc = json.NewEncoder(&s.scratch)
	s.enc.SetEscapeHTML(false)
	s.lastSend = t.now()
	t.appendRecord("start", func(seq uint64, ns int64) any {
		return &tapStartRecord{tapEnvelope: t.envelope("start", seq, ns), Version: t.version, Tap: t.settingsDoc()}
	})
	for !t.loop() {
	}
}

// loop runs the tap until it is stopped. It returns false after recovering
// from a panic, so run calls it again.
func (t *Tap) loop() (stopped bool) {
	defer func() {
		if r := recover(); r != nil {
			RecordTapPanic()
			log.Error("traffic tap: recovered from panic", "panic", r)
			t.abandonBatch(tapReasonInternal)
			stopped = false
		}
	}()
	timer := time.NewTimer(t.nextWake())
	defer timer.Stop()
	for {
		select {
		case ev := <-t.events:
			t.handle(ev)
		case <-timer.C:
			t.tick()
		case <-t.stopCh:
			t.drainAndStop()
			return true
		}
		timer.Reset(t.nextWake())
	}
}

func (t *Tap) nextWake() time.Duration {
	s := &t.sink
	now := t.now()
	var at time.Time
	if s.batch.n > 0 {
		at = s.batch.openedAt.Add(t.cfg.flushInterval)
	} else {
		at = s.lastSend.Add(t.cfg.heartbeatInterval)
	}
	if d := at.Sub(now); d > 0 {
		return d
	}
	return 0
}

// tick handles the timer: flush a batch whose interval is up, or send a
// heartbeat when nothing was sent for heartbeat_interval.
func (t *Tap) tick() {
	s := &t.sink
	now := t.now()
	t.collectQueueDrops()
	t.emitPendingGaps()
	if s.batch.n > 0 {
		if !now.Before(s.batch.openedAt.Add(t.cfg.flushInterval)) {
			t.flush()
		}
		return
	}
	if !now.Before(s.lastSend.Add(t.cfg.heartbeatInterval)) {
		t.appendRecord("heartbeat", func(seq uint64, ns int64) any { return t.envelope("heartbeat", seq, ns) })
		t.flush()
	}
}

// handle numbers, encodes and batches one event.
func (t *Tap) handle(ev *tapEvent) {
	t.queuedBytes.Add(-ev.size)
	t.collectQueueDrops()
	seq, ok := t.encodeEvent(ev)
	putTapEvent(ev)
	if !ok {
		now := t.now().UnixNano()
		t.addGap(tapGap{first: seq, last: seq, fromNs: now, toNs: now, reasons: map[string]uint64{tapReasonInternal: 1}})
		RecordTapDropped(tapReasonInternal, 1)
	}
	if t.batchFull() {
		t.flush()
	}
}

// encodeEvent assigns the event its sequence number and appends its record to
// the batch. A panic while encoding loses only this record.
func (t *Tap) encodeEvent(ev *tapEvent) (seq uint64, ok bool) {
	t.emitPendingGaps()
	s := &t.sink
	seq = s.nextSeq
	s.nextSeq++
	defer func() {
		if r := recover(); r != nil {
			RecordTapPanic()
			log.Error("traffic tap: recovered from panic encoding a record", "panic", r)
			ok = false
		}
	}()
	if t.onEncode != nil {
		t.onEncode(ev)
	}
	kind, rec := t.eventRecord(ev, seq)
	line, err := t.encodeLine(rec)
	if err != nil {
		log.Warn("traffic tap: cannot encode record", "kind", kind, "err", err)
		return seq, false
	}
	t.appendLine(seq, ev.at.UnixNano(), line, nil)
	RecordTapRecord(kind)
	return seq, true
}

// appendRecord appends a record the tap makes itself (start, heartbeat,
// stop), after any pending gap records.
func (t *Tap) appendRecord(kind string, build func(seq uint64, ns int64) any) {
	t.emitPendingGaps()
	s := &t.sink
	seq := s.nextSeq
	s.nextSeq++
	ns := t.now().UnixNano()
	line, err := t.encodeLine(build(seq, ns))
	if err != nil {
		t.addGap(tapGap{first: seq, last: seq, fromNs: ns, toNs: ns, reasons: map[string]uint64{tapReasonInternal: 1}})
		return
	}
	t.appendLine(seq, ns, line, nil)
	RecordTapRecord(kind)
}

func (t *Tap) encodeLine(rec any) ([]byte, error) {
	s := &t.sink
	s.scratch.Reset()
	if err := s.enc.Encode(rec); err != nil {
		return nil, err
	}
	return s.scratch.Bytes(), nil
}

func (t *Tap) appendLine(seq uint64, ns int64, line []byte, gap *tapGap) {
	b := &t.sink.batch
	if b.n == 0 {
		b.firstSeq, b.firstNs, b.openedAt = seq, ns, t.now()
	}
	b.buf.Write(line)
	b.n++
	b.lastSeq, b.lastNs = seq, ns
	if gap != nil {
		b.gaps = append(b.gaps, *gap)
	}
}

func (t *Tap) batchFull() bool {
	b := &t.sink.batch
	return b.n >= t.cfg.batchMaxRecords || b.buf.Len() >= t.cfg.batchMaxBytes
}

// collectQueueDrops numbers the records the request path dropped since the
// last call and turns them into a pending gap. Dropped records are numbered
// when the tap notices them, so every sequence number is either delivered
// or inside exactly one gap range.
func (t *Tap) collectQueueDrops() {
	n := t.qDropped.Swap(0)
	if n == 0 {
		return
	}
	from, to := t.qDropFirstNs.Swap(0), t.qDropLastNs.Swap(0)
	now := t.now().UnixNano()
	if from == 0 {
		from = to
	}
	if from == 0 {
		from = now
	}
	if to < from {
		to = from
	}
	s := &t.sink
	first := s.nextSeq
	s.nextSeq += n
	t.addGap(tapGap{first: first, last: first + n - 1, fromNs: from, toNs: to, reasons: map[string]uint64{tapReasonQueueFull: n}})
}

// addGap adds a range to the pending gaps, merging adjacent ranges.
func (t *Tap) addGap(g tapGap) {
	s := &t.sink
	s.pending = append(s.pending, g)
	sort.Slice(s.pending, func(i, j int) bool { return s.pending[i].first < s.pending[j].first })
	merged := s.pending[:1]
	for _, p := range s.pending[1:] {
		last := &merged[len(merged)-1]
		if p.first <= last.last+1 {
			last.merge(p)
		} else {
			merged = append(merged, p)
		}
	}
	s.pending = merged
}

// emitPendingGaps writes a gap record for every pending range.
func (t *Tap) emitPendingGaps() {
	s := &t.sink
	if len(s.pending) == 0 {
		return
	}
	pending := s.pending
	s.pending = nil
	for i := range pending {
		g := pending[i]
		seq := s.nextSeq
		s.nextSeq++
		ns := t.now().UnixNano()
		line, err := t.encodeLine(&tapGapRecord{
			tapEnvelope: t.envelope("gap", seq, ns),
			Dropped:     g.count(),
			FirstSeq:    g.first,
			LastSeq:     g.last,
			FromNs:      g.fromNs,
			ToNs:        g.toNs,
			Reasons:     g.reasons,
		})
		if err != nil {
			// Cannot happen for this fixed shape; keep the range pending.
			s.pending = append(s.pending, g)
			continue
		}
		t.appendLine(seq, ns, line, &g)
		RecordTapRecord("gap")
	}
}

// abandonBatch drops the batch under construction (after a panic) and
// reports it as a gap.
func (t *Tap) abandonBatch(reason string) {
	b := &t.sink.batch
	if b.n == 0 {
		return
	}
	t.loseBatch(reason)
}

// loseBatch turns the current batch, including the ranges its gap records
// described, into one pending gap.
func (t *Tap) loseBatch(reason string) {
	b := &t.sink.batch
	g := tapGap{first: b.firstSeq, last: b.lastSeq, fromNs: b.firstNs, toNs: b.lastNs, reasons: map[string]uint64{}}
	var described uint64
	for _, cg := range b.gaps {
		g.merge(cg)
		described += cg.count()
	}
	// The batch's own records are every number in the range not described by
	// a carried gap.
	own := g.count() - described
	g.reasons[reason] += own
	RecordTapDropped(reason, own)
	b.reset()
	t.addGap(g)
}

// flush sends the current batch, retrying per the retry policy. On failure
// the batch's records become a gap.
func (t *Tap) flush() {
	s := &t.sink
	if s.batch.n == 0 {
		return
	}
	s.lastSend = t.now()
	if t.send() {
		RecordTapBatch(true)
		s.batch.reset()
	} else {
		RecordTapBatch(false)
		t.loseBatch(tapReasonSink)
	}
	s.lastSend = t.now()
	RecordTapQueue(len(t.events), t.queuedBytes.Load())
}

func (t *Tap) send() (ok bool) {
	s := &t.sink
	b := &s.batch
	defer func() {
		if r := recover(); r != nil {
			RecordTapPanic()
			log.Error("traffic tap: recovered from panic sending a batch", "panic", r)
			ok = false
		}
	}()
	body := b.buf.Bytes()
	if t.cfg.gzip {
		s.gzBuf.Reset()
		if s.gz == nil {
			s.gz = gzip.NewWriter(&s.gzBuf)
		} else {
			s.gz.Reset(&s.gzBuf)
		}
		if _, err := s.gz.Write(body); err != nil {
			return false
		}
		if err := s.gz.Close(); err != nil {
			return false
		}
		body = s.gzBuf.Bytes()
	}

	deadline := t.now().Add(t.cfg.retryMaxDuration)
	if !s.hardDeadline.IsZero() && s.hardDeadline.Before(deadline) {
		deadline = s.hardDeadline
	}
	backoff := t.cfg.retryBackoff
	for attempt := 1; ; attempt++ {
		err := t.post(body, deadline)
		if err == nil {
			return true
		}
		log.Debug("traffic tap: batch post failed", "attempt", attempt, "records", b.n, "err", err)
		if attempt >= t.cfg.retryMaxAttempts || !t.now().Add(backoff).Before(deadline) {
			log.Warn("traffic tap: dropping batch after failed posts", "attempts", attempt, "records", b.n, "first_seq", b.firstSeq, "last_seq", b.lastSeq, "err", err)
			return false
		}
		select {
		case <-time.After(backoff):
		case <-t.stopCh:
			if s.hardDeadline.IsZero() {
				// Shutting down: give up on this batch; drainAndStop accounts for it.
				return false
			}
			// Already in shutdown: stopCh is closed for good, sleep normally.
			time.Sleep(backoff)
		}
		backoff *= 2
		if backoff > tapMaxRetryBackoff {
			backoff = tapMaxRetryBackoff
		}
	}
}

func (t *Tap) post(body []byte, deadline time.Time) error {
	b := &t.sink.batch
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.sinkURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	if t.cfg.gzip {
		req.Header.Set("Content-Encoding", "gzip")
	}
	req.Header.Set("X-Tap-Instance", t.cfg.instance)
	req.Header.Set("X-Tap-Batch-First-Seq", strconv.FormatUint(b.firstSeq, 10))
	req.Header.Set("X-Tap-Batch-Last-Seq", strconv.FormatUint(b.lastSeq, 10))
	start := time.Now()
	res, err := t.client.Do(req)
	if err != nil {
		RecordTapPost(false, time.Since(start))
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	_ = res.Body.Close()
	ok := res.StatusCode >= 200 && res.StatusCode < 300
	RecordTapPost(ok, time.Since(start))
	if !ok {
		return fmt.Errorf("collector answered HTTP %d", res.StatusCode)
	}
	return nil
}

// drainAndStop sends what is queued, then the stop record, within
// shutdown_timeout. Records still queued when 80% of it is used up are
// reported in a gap with reason shutdown, so the stop record has time to go.
func (t *Tap) drainAndStop() {
	s := &t.sink
	start := t.now()
	s.hardDeadline = start.Add(t.cfg.shutdownTimeout)
	drainUntil := start.Add(t.cfg.shutdownTimeout * 4 / 5)
drain:
	for t.now().Before(drainUntil) {
		select {
		case ev := <-t.events:
			t.handle(ev)
		default:
			break drain
		}
	}
	var left uint64
	var leftFrom, leftTo int64
	for {
		select {
		case ev := <-t.events:
			t.queuedBytes.Add(-ev.size)
			ns := ev.at.UnixNano()
			if leftFrom == 0 || ns < leftFrom {
				leftFrom = ns
			}
			if ns > leftTo {
				leftTo = ns
			}
			putTapEvent(ev)
			left++
			continue
		default:
		}
		break
	}
	t.collectQueueDrops()
	if left > 0 {
		first := s.nextSeq
		s.nextSeq += left
		t.addGap(tapGap{first: first, last: first + left - 1, fromNs: leftFrom, toNs: leftTo, reasons: map[string]uint64{tapReasonShutdown: left}})
		RecordTapDropped(tapReasonShutdown, left)
		log.Warn("traffic tap: shutdown deadline reached with records queued", "dropped", left)
	}
	t.appendRecord("stop", func(seq uint64, ns int64) any { return t.envelope("stop", seq, ns) })
	t.flush()
}
