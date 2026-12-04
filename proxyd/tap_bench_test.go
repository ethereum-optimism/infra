package proxyd

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// These benchmarks measure what the traffic tap costs the request path at
// each hook: with the tap disabled (a nil *Tap), and enabled, where the hook
// builds its event and does one non-blocking send. A goroutine drains the
// queue the way the tap goroutine does, without encoding, so "enabled"
// measures the enqueue alone.

func benchTap(b *testing.B) (*Tap, func()) {
	tap, err := NewTap(TrafficTapConfig{
		Enabled:        true,
		SinkURL:        "http://127.0.0.1:1/ingest",
		Instance:       "bench",
		RequestMethods: []string{"*"},
		ClientAttempts: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case ev := <-tap.events:
				tap.queuedBytes.Add(-ev.size)
				putTapEvent(ev)
			case <-done:
				return
			}
		}
	}()
	return tap, func() { close(done) }
}

var (
	benchReqBody = []byte(`{"jsonrpc":"2.0","method":"eth_getBlockByNumber","params":["0x101",false],"id":1}`)
	benchResBody = []byte(`{"jsonrpc":"2.0","id":1,"result":{"number":"0x101","hash":"0xabc"}}`)
)

func attemptHook(ctx context.Context, tap *Tap, src tapAttemptSrc) {
	if !tap.wantsAttempt(src) {
		return
	}
	now := time.Now()
	obs := tapAttemptObs{start: now, readAt: now, status: 200, reqBody: benchReqBody, resBody: benchResBody}
	tap.observeAttempt(ctx, "backend", src, &obs, nil)
}

func BenchmarkTapAttemptHook(b *testing.B) {
	ctx := context.WithValue(context.Background(), ContextKeyReqID, "0123456789abcdef0123") // nolint:staticcheck
	src := tapAttemptSrc{group: "main"}
	b.Run("disabled", func(b *testing.B) {
		var tap *Tap
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			attemptHook(ctx, tap, src)
		}
	})
	b.Run("enabled", func(b *testing.B) {
		tap, stop := benchTap(b)
		defer stop()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			attemptHook(ctx, tap, src)
		}
	})
	b.Run("enabled_poller_only", func(b *testing.B) {
		// client_attempts off: the client hook is a flag check.
		tap, stop := benchTap(b)
		defer stop()
		tap.cfg.clientAttempts, tap.cfg.pollerAttempts = false, true
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			attemptHook(ctx, tap, src)
		}
	})
	b.Run("enabled_queue_full", func(b *testing.B) {
		tap, err := NewTap(TrafficTapConfig{Enabled: true, SinkURL: "http://127.0.0.1:1/x", ClientAttempts: true, QueueMaxRecords: 1})
		if err != nil {
			b.Fatal(err)
		}
		attemptHook(ctx, tap, src) // fill the queue; nothing drains it
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			attemptHook(ctx, tap, src)
		}
	})
}

// requestHooks runs every request-record hook one single-call HTTP request
// passes through.
func requestHooks(ctx context.Context, tap *Tap, req *RPCReq, res []*RPCRes) {
	var tr *tapRequests
	var te *tapReqElem
	if tap.wantsRequest(req.Method) {
		te = tap.requestElem(&tr, ctx, 1, false, 0, req.Method, req.Params)
	}
	te.reject("") // the nil-safe call prepareRPCForForward makes
	if tr != nil {
		tr.elems[0].forwarded = true
		tr.answered(0, "main/backend", time.Now())
		tap.emitRequests(tr, res, nil)
	}
}

func BenchmarkTapRequestHooks(b *testing.B) {
	ctx := context.WithValue(context.Background(), ContextKeyReqID, "0123456789abcdef0123") // nolint:staticcheck
	ctx = context.WithValue(ctx, ContextKeyReqReceivedAt, time.Now())                       // nolint:staticcheck
	req := &RPCReq{JSONRPC: "2.0", Method: "eth_getBlockByNumber", Params: json.RawMessage(`["latest",false]`), ID: json.RawMessage("1")}
	res := []*RPCRes{NewRPCRes(req.ID, map[string]any{"number": "0x101", "hash": "0xabc"})}
	b.Run("disabled", func(b *testing.B) {
		var tap *Tap
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			requestHooks(ctx, tap, req, res)
		}
	})
	b.Run("enabled", func(b *testing.B) {
		tap, stop := benchTap(b)
		defer stop()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			requestHooks(ctx, tap, req, res)
		}
	})
	b.Run("enabled_poller_only", func(b *testing.B) {
		tap, stop := benchTap(b)
		defer stop()
		tap.reqAll, tap.cfg.clientAttempts, tap.cfg.pollerAttempts = false, false, true
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			requestHooks(ctx, tap, req, res)
		}
	})
	b.Run("enabled_other_methods_only", func(b *testing.B) {
		tap, stop := benchTap(b)
		defer stop()
		tap.reqAll = false
		tap.reqMethods = map[string]bool{"eth_sendRawTransaction": true}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			requestHooks(ctx, tap, req, res)
		}
	})
}

// BenchmarkTapEncode measures the tap goroutine's per-record work (not on
// the request path), for sizing.
func BenchmarkTapEncode(b *testing.B) {
	tap, err := NewTap(TrafficTapConfig{Enabled: true, SinkURL: "http://127.0.0.1:1/x", ClientAttempts: true})
	if err != nil {
		b.Fatal(err)
	}
	tap.sink.nextSeq = 1
	tap.sink.enc = json.NewEncoder(&tap.sink.scratch)
	ev := &tapEvent{kind: tapEvAttempt, at: time.Now(), backend: "b", group: "g", start: time.Now(), status: 200, reqBody: benchReqBody, resBody: benchResBody}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, rec := tap.eventRecord(ev, uint64(i))
		if _, err := tap.encodeLine(rec); err != nil {
			b.Fatal(err)
		}
	}
}
