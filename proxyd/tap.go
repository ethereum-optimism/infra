package proxyd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum-optimism/optimism/op-service/log"
)

// Version is the proxyd version string reported in the traffic tap's start
// record. cmd/proxyd sets it from its build-time version.
var Version = ""

const (
	tapDefaultQueueMaxRecords   = 65536
	tapDefaultQueueMaxBytes     = 64 << 20
	tapDefaultBatchMaxRecords   = 1000
	tapDefaultBatchMaxBytes     = 1 << 20
	tapDefaultFlushInterval     = 250 * time.Millisecond
	tapDefaultHeartbeatInterval = time.Second
	tapDefaultSinkTimeout       = 5 * time.Second
	tapDefaultRetryMaxAttempts  = 5
	tapDefaultRetryMaxDuration  = 15 * time.Second
	tapDefaultRetryBackoff      = 100 * time.Millisecond
	tapMaxRetryBackoff          = 2 * time.Second
	tapDefaultMaxBodyBytes      = 262144
	tapDefaultShutdownTimeout   = 5 * time.Second

	// tapEventOverhead is charged against queue_max_bytes for every queued
	// record on top of the byte slices it references.
	tapEventOverhead = 256
	// tapUnknownResultBytes is charged for a request record's result, whose
	// encoded size is unknown until the tap goroutine encodes it.
	tapUnknownResultBytes = 512
)

type tapBodyMode uint8

const (
	tapBodyFull tapBodyMode = iota
	tapBodyIdentity
	tapBodyNone
)

func (m tapBodyMode) String() string {
	switch m {
	case tapBodyIdentity:
		return "identity"
	case tapBodyNone:
		return "none"
	default:
		return "full"
	}
}

func parseTapBodyMode(s string, def tapBodyMode) (tapBodyMode, error) {
	switch s {
	case "":
		return def, nil
	case "full":
		return tapBodyFull, nil
	case "identity":
		return tapBodyIdentity, nil
	case "none":
		return tapBodyNone, nil
	default:
		return 0, fmt.Errorf("unknown body mode %q (want full, identity or none)", s)
	}
}

// tapSettings is the validated, defaulted form of TrafficTapConfig.
type tapSettings struct {
	instance          string
	queueMaxRecords   int
	queueMaxBytes     int64
	batchMaxRecords   int
	batchMaxBytes     int
	flushInterval     time.Duration
	heartbeatInterval time.Duration
	sinkTimeout       time.Duration
	retryMaxAttempts  int
	retryMaxDuration  time.Duration
	retryBackoff      time.Duration
	gzip              bool
	requestMethods    []string
	clientAttempts    bool
	pollerAttempts    bool
	consensus         bool
	paramsMode        tapBodyMode
	resultMode        tapBodyMode
	maxBodyBytes      int
	shutdownTimeout   time.Duration
}

func validateTapConfig(cfg TrafficTapConfig) (tapSettings, string, error) {
	var s tapSettings
	fail := func(format string, args ...any) (tapSettings, string, error) {
		return tapSettings{}, "", fmt.Errorf("traffic_tap: "+format, args...)
	}

	sinkURL, err := ReadFromEnvOrConfig(cfg.SinkURL)
	if err != nil {
		return fail("sink_url: %v", err)
	}
	if sinkURL == "" {
		return fail("sink_url is required when the tap is enabled")
	}
	u, err := url.Parse(sinkURL)
	// The parse error would echo the URL, which may carry credentials.
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fail("sink_url must be an absolute http or https URL")
	}

	s.instance = cfg.Instance
	if s.instance == "" {
		host, err := os.Hostname()
		if err != nil || host == "" {
			return fail("instance is not set and the hostname is unavailable: %v", err)
		}
		s.instance = host
	}

	type intField struct {
		name string
		v    int64
	}
	for _, f := range []intField{
		{"queue_max_records", int64(cfg.QueueMaxRecords)},
		{"queue_max_bytes", cfg.QueueMaxBytes},
		{"batch_max_records", int64(cfg.BatchMaxRecords)},
		{"batch_max_bytes", int64(cfg.BatchMaxBytes)},
		{"retry_max_attempts", int64(cfg.RetryMaxAttempts)},
		{"max_body_bytes", int64(cfg.MaxBodyBytes)},
		{"flush_interval", int64(cfg.FlushInterval)},
		{"heartbeat_interval", int64(cfg.HeartbeatInterval)},
		{"sink_timeout", int64(cfg.SinkTimeout)},
		{"retry_max_duration", int64(cfg.RetryMaxDuration)},
		{"retry_backoff", int64(cfg.RetryBackoff)},
		{"shutdown_timeout", int64(cfg.ShutdownTimeout)},
	} {
		if f.v < 0 {
			return fail("%s must not be negative", f.name)
		}
	}

	s.queueMaxRecords = orDefault(cfg.QueueMaxRecords, tapDefaultQueueMaxRecords)
	s.queueMaxBytes = orDefault(cfg.QueueMaxBytes, tapDefaultQueueMaxBytes)
	s.batchMaxRecords = orDefault(cfg.BatchMaxRecords, tapDefaultBatchMaxRecords)
	s.batchMaxBytes = orDefault(cfg.BatchMaxBytes, tapDefaultBatchMaxBytes)
	s.flushInterval = orDefault(time.Duration(cfg.FlushInterval), tapDefaultFlushInterval)
	s.heartbeatInterval = orDefault(time.Duration(cfg.HeartbeatInterval), tapDefaultHeartbeatInterval)
	s.sinkTimeout = orDefault(time.Duration(cfg.SinkTimeout), tapDefaultSinkTimeout)
	s.retryMaxAttempts = orDefault(cfg.RetryMaxAttempts, tapDefaultRetryMaxAttempts)
	s.retryMaxDuration = orDefault(time.Duration(cfg.RetryMaxDuration), tapDefaultRetryMaxDuration)
	s.retryBackoff = orDefault(time.Duration(cfg.RetryBackoff), tapDefaultRetryBackoff)
	s.maxBodyBytes = orDefault(cfg.MaxBodyBytes, tapDefaultMaxBodyBytes)
	s.shutdownTimeout = orDefault(time.Duration(cfg.ShutdownTimeout), tapDefaultShutdownTimeout)
	s.gzip = cfg.Gzip == nil || *cfg.Gzip

	if s.paramsMode, err = parseTapBodyMode(cfg.ParamsMode, tapBodyFull); err != nil {
		return fail("params_mode: %v", err)
	}
	if s.resultMode, err = parseTapBodyMode(cfg.ResultMode, tapBodyIdentity); err != nil {
		return fail("result_mode: %v", err)
	}

	for _, m := range cfg.RequestMethods {
		if m == "" {
			return fail("request_methods must not contain an empty method name")
		}
		if m == "*" && len(cfg.RequestMethods) != 1 {
			return fail(`request_methods: "*" must be the only entry`)
		}
	}
	s.requestMethods = cfg.RequestMethods
	s.clientAttempts = cfg.ClientAttempts
	s.pollerAttempts = cfg.PollerAttempts
	s.consensus = cfg.Consensus
	return s, sinkURL, nil
}

func orDefault[T int | int64 | time.Duration](v, def T) T {
	if v == 0 {
		return def
	}
	return v
}

// Tap is the traffic tap. The request path, the backends and the consensus
// pollers hand it events through the observe methods, each of which builds a
// small struct referencing data that already exists and does one non-blocking
// channel send. Everything else — JSON parsing, hashing, size caps, encoding,
// gzip, HTTP — happens on the tap's own goroutine. A nil *Tap is valid and
// means the tap is disabled: every hook is then a nil check.
type Tap struct {
	cfg     tapSettings
	sinkURL string
	boot    int64
	version string
	client  *http.Client

	events      chan *tapEvent
	queuedBytes atomic.Int64

	reqAll     bool
	reqMethods map[string]bool

	// Producer-side accounting of records dropped because the queue was full.
	// The tap goroutine numbers and reports them.
	qDropped     atomic.Uint64
	qDropFirstNs atomic.Int64
	qDropLastNs  atomic.Int64

	started  atomic.Bool
	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}

	now func() time.Time
	// onEncode, when set (tests only), runs on the tap goroutine before each
	// event is encoded.
	onEncode func(*tapEvent)

	// State below is owned by the tap goroutine.
	sink tapSinkState
}

// NewTap validates the configuration and builds a tap. It does not start the
// tap's goroutine; events observed before Start wait in the queue.
func NewTap(cfg TrafficTapConfig) (*Tap, error) {
	s, sinkURL, err := validateTapConfig(cfg)
	if err != nil {
		return nil, err
	}
	t := &Tap{
		cfg:     s,
		sinkURL: sinkURL,
		boot:    time.Now().UnixNano(),
		version: proxydVersion(),
		client: &http.Client{
			Timeout: s.sinkTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		events: make(chan *tapEvent, s.queueMaxRecords),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
		now:    time.Now,
	}
	if len(s.requestMethods) == 1 && s.requestMethods[0] == "*" {
		t.reqAll = true
	} else if len(s.requestMethods) > 0 {
		t.reqMethods = make(map[string]bool, len(s.requestMethods))
		for _, m := range s.requestMethods {
			t.reqMethods[m] = true
		}
	}
	if !t.reqAll && t.reqMethods == nil && !s.clientAttempts && !s.pollerAttempts && !s.consensus {
		log.Warn("traffic_tap is enabled but records nothing besides start, heartbeat and stop; set request_methods, client_attempts, poller_attempts or consensus")
	}
	return t, nil
}

func proxydVersion() string {
	if Version != "" {
		return Version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "unknown"
}

// Start launches the tap goroutine. Its first record is the start record.
func (t *Tap) Start() {
	if t == nil || !t.started.CompareAndSwap(false, true) {
		return
	}
	go t.run()
	u, _ := url.Parse(t.sinkURL)
	log.Info("traffic tap started",
		"instance", t.cfg.instance,
		"sink_host", u.Host, // never the full URL: it may carry credentials
		"request_methods", t.cfg.requestMethods,
		"client_attempts", t.cfg.clientAttempts,
		"poller_attempts", t.cfg.pollerAttempts,
		"consensus", t.cfg.consensus,
	)
}

// Shutdown sends what is queued, then the stop record, within
// shutdown_timeout, and stops the tap goroutine. Hooks called afterwards
// keep working: their records are dropped and counted.
func (t *Tap) Shutdown() {
	if t == nil {
		return
	}
	t.stopOnce.Do(func() {
		if !t.started.Load() {
			return
		}
		close(t.stopCh)
		select {
		case <-t.doneCh:
		case <-time.After(t.cfg.shutdownTimeout + t.cfg.sinkTimeout):
			log.Warn("traffic tap did not stop within its shutdown timeout")
		}
	})
}

// --- events -----------------------------------------------------------------

type tapEventKind uint8

const (
	tapEvRequest tapEventKind = iota + 1
	tapEvAttempt
	tapEvConsensus
)

// tapReqElem is what the request path learns about one client JSON-RPC
// element before its answer exists. Every field references data that is never
// mutated after it is stored here (see the README's notes on the tap).
type tapReqElem struct {
	want   bool
	method string
	// params is the element's params slice as parsed from the client
	// request. Block-tag rewriting and consensus_getReceipts translation
	// assign a new slice to RPCReq.Params rather than writing into this one,
	// so keeping the slice header keeps the client's original bytes.
	params json.RawMessage
	// servedBy is "<group>/<backend>", "cache" or "proxyd".
	servedBy string
	done     time.Time
	// forwarded is set once the element is handed to a backend group.
	forwarded bool
	// rejectedBy names the check that answered the element locally, if any.
	rejectedBy string
}

// tapEvent is one queued record. The request path fills only references and
// scalars; the tap goroutine does all the work of turning it into JSON.
type tapEvent struct {
	kind tapEventKind
	at   time.Time
	size int64

	reqID string
	group string

	// request
	recv      time.Time
	transport string
	auth      string
	batchN    int // 0 when the client request was not a batch
	batchIdx  int
	r         tapReqElem
	res       *RPCRes
	wholesale *RPCErr // the error the client got instead of res

	// attempt
	backend string
	poller  bool
	start   time.Time
	dur     time.Duration
	status  int
	reqBody []byte
	resBody []byte
	err     error

	// consensus
	view tapConsensusView
}

type tapConsensusView struct {
	latest, safe, finalized uint64
	latestHash              string
	healthy                 []string
}

func (v *tapConsensusView) equal(o *tapConsensusView) bool {
	if v.latest != o.latest || v.safe != o.safe || v.finalized != o.finalized ||
		v.latestHash != o.latestHash || len(v.healthy) != len(o.healthy) {
		return false
	}
	for i := range v.healthy {
		if v.healthy[i] != o.healthy[i] {
			return false
		}
	}
	return true
}

var tapEventPool = sync.Pool{New: func() any { return new(tapEvent) }}

func getTapEvent() *tapEvent {
	return tapEventPool.Get().(*tapEvent)
}

func putTapEvent(ev *tapEvent) {
	*ev = tapEvent{}
	tapEventPool.Put(ev)
}

// enqueue is the only place the request path touches the queue: one
// non-blocking send. A full queue (records or bytes) drops and counts.
func (t *Tap) enqueue(ev *tapEvent) {
	if t.queuedBytes.Add(ev.size) > t.cfg.queueMaxBytes {
		t.queuedBytes.Add(-ev.size)
		t.dropQueueFull(ev)
		return
	}
	select {
	case t.events <- ev:
	default:
		t.queuedBytes.Add(-ev.size)
		t.dropQueueFull(ev)
	}
}

func (t *Tap) dropQueueFull(ev *tapEvent) {
	ns := ev.at.UnixNano()
	putTapEvent(ev)
	t.qDropFirstNs.CompareAndSwap(0, ns)
	t.qDropLastNs.Store(ns)
	t.qDropped.Add(1)
	tapDroppedQueueFull.Inc()
}

// --- hooks: client requests ---------------------------------------------------

// wantsRequests reports whether any client method gets request records.
func (t *Tap) wantsRequests() bool {
	return t != nil && (t.reqAll || t.reqMethods != nil)
}

// wantsRequest reports whether method gets request records.
func (t *Tap) wantsRequest(method string) bool {
	return t != nil && (t.reqAll || t.reqMethods[method])
}

// reject notes which check answered the element locally. Nil-safe, so the
// request path calls it without a check of its own.
func (e *tapReqElem) reject(by string) {
	if e != nil {
		e.rejectedBy = by
	}
}

// tapRequests carries request-record state through one HTTP request. It is
// created on the request's first element whose method the tap records.
type tapRequests struct {
	recv    time.Time
	reqID   string
	auth    string
	isBatch bool
	elems   []tapReqElem
	one     [1]tapReqElem // elems for a single call, saving an allocation
}

func tapAuthAlias(ctx context.Context) string {
	alias, _ := ctx.Value(ContextKeyAuth).(string)
	return alias
}

func (t *Tap) beginRequests(ctx context.Context, n int, isBatch bool) *tapRequests {
	tr := &tapRequests{
		recv:    GetReqReceivedAt(ctx),
		reqID:   GetReqID(ctx),
		auth:    tapAuthAlias(ctx),
		isBatch: isBatch,
	}
	if n == 1 {
		tr.elems = tr.one[:]
	} else {
		tr.elems = make([]tapReqElem, n)
	}
	return tr
}

// requestElem records element i of an n-element HTTP request: its method
// ("" for an element that did not parse) and the params exactly as the
// client sent them. The caller has checked wantsRequest(method). *tr is
// created on first use.
func (t *Tap) requestElem(tr **tapRequests, ctx context.Context, n int, isBatch bool, i int, method string, params json.RawMessage) *tapReqElem {
	if *tr == nil {
		*tr = t.beginRequests(ctx, n, isBatch)
	}
	e := &(*tr).elems[i]
	e.want, e.method, e.params = true, method, params
	return e
}

// answered marks element i as answered by servedBy now.
func (tr *tapRequests) answered(i int, servedBy string, at time.Time) {
	e := &tr.elems[i]
	if e.want {
		e.servedBy, e.done = servedBy, at
	}
}

// emitRequests enqueues one request record per recorded element. res holds
// the per-element answers; when the client instead got one error for the
// whole request, res is nil and wholesale is that error.
func (t *Tap) emitRequests(tr *tapRequests, res []*RPCRes, wholesale *RPCErr) {
	now := t.now()
	for i := range tr.elems {
		e := &tr.elems[i]
		if !e.want {
			continue
		}
		ev := getTapEvent()
		ev.kind, ev.at = tapEvRequest, now
		ev.reqID, ev.recv, ev.auth, ev.transport = tr.reqID, tr.recv, tr.auth, RPCRequestSourceHTTP
		if tr.isBatch {
			ev.batchN, ev.batchIdx = len(tr.elems), i
		}
		ev.r = *e
		if wholesale != nil || i >= len(res) {
			// The client got one error for the whole request, now.
			ev.wholesale = wholesale
			ev.r.done = now
			ev.r.servedBy = BackendProxyd
		} else {
			ev.res = res[i]
		}
		if ev.r.servedBy == "" {
			ev.r.servedBy = BackendProxyd
		}
		if ev.r.done.IsZero() {
			ev.r.done = now
		}
		ev.size = tapEventOverhead + int64(len(e.params)) + tapUnknownResultBytes + int64(responseRawLen(ev.res))
		t.enqueue(ev)
	}
}

// beginWSRequest starts the request record for one WS message handled on
// the RPC path, only when wantsRequest(req.Method).
func (t *Tap) beginWSRequest(ctx context.Context, req *RPCReq) *tapEvent {
	ev := getTapEvent()
	ev.kind = tapEvRequest
	ev.recv, ev.reqID, ev.auth, ev.transport = GetReqReceivedAt(ctx), GetReqID(ctx), tapAuthAlias(ctx), RPCRequestSourceWS
	ev.r = tapReqElem{want: true, method: req.Method, params: req.Params}
	return ev
}

// endWSRequest enqueues the record begun by beginWSRequest.
func (t *Tap) endWSRequest(ev *tapEvent, res *RPCRes, servedBy string) {
	ev.at = t.now()
	ev.r.done = ev.at
	if servedBy == "" || (res != nil && res.servedLocally) {
		servedBy = BackendProxyd
	}
	ev.r.servedBy = servedBy
	ev.res = res
	ev.size = tapEventOverhead + int64(len(ev.r.params)) + tapUnknownResultBytes + int64(responseRawLen(res))
	t.enqueue(ev)
}

// responseRawLen is the backend response size doForward noted on res when
// the tap is enabled, so queue_max_bytes accounts for results it keeps alive.
func responseRawLen(res *RPCRes) int {
	if res == nil {
		return 0
	}
	return res.tapRawLen
}

// --- hooks: backend exchanges -------------------------------------------------

// tapAttemptSrc says on whose behalf a backend exchange is made.
type tapAttemptSrc struct {
	group  string
	poller bool
}

// wantsAttempt reports whether exchanges from src are recorded.
func (t *Tap) wantsAttempt(src tapAttemptSrc) bool {
	if t == nil {
		return false
	}
	if src.poller {
		return t.cfg.pollerAttempts
	}
	return t.cfg.clientAttempts
}

// tapAttemptObs is filled by doForward as the exchange progresses. body and
// resBody are the exact bytes sent and received; neither is reused or
// mutated by proxyd afterwards (body comes from json.Marshal, resBody from
// io.ReadAll).
type tapAttemptObs struct {
	start   time.Time
	readAt  time.Time
	status  int
	reqBody []byte
	resBody []byte
}

func (t *Tap) observeAttempt(ctx context.Context, backend string, src tapAttemptSrc, obs *tapAttemptObs, err error) {
	if obs.start.IsZero() {
		return // no HTTP request was sent
	}
	ev := getTapEvent()
	ev.kind = tapEvAttempt
	ev.at = t.now()
	end := obs.readAt
	if end.IsZero() {
		end = ev.at
	}
	ev.backend, ev.group, ev.poller = backend, src.group, src.poller
	if !src.poller {
		ev.reqID = GetReqID(ctx)
	}
	ev.start, ev.dur, ev.status = obs.start, end.Sub(obs.start), obs.status
	ev.reqBody, ev.resBody, ev.err = obs.reqBody, obs.resBody, err
	ev.size = tapEventOverhead + int64(len(obs.reqBody)) + int64(len(obs.resBody))
	t.enqueue(ev)
}

// --- hooks: consensus -----------------------------------------------------------

func (t *Tap) wantsConsensus() bool {
	return t != nil && t.cfg.consensus
}

func (t *Tap) observeConsensus(group string, view tapConsensusView) {
	ev := getTapEvent()
	ev.kind, ev.at, ev.group, ev.view = tapEvConsensus, t.now(), group, view
	ev.size = tapEventOverhead + int64(16*len(view.healthy))
	t.enqueue(ev)
}

// tapRejectedBy labels for checks that answer a submission locally.
const (
	tapRejectInvalid      = "invalid_request"
	tapRejectNotAllowed   = "method_not_whitelisted"
	tapRejectRateLimit    = "rate_limit"
	tapRejectDecode       = "decode"
	tapRejectWholesale    = "request_failed"
	tapRejectNotForwarded = "not_forwarded"
)
