package proxyd

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

// tapTestCollector is an HTTP collector that keeps every record it accepts.
type tapTestCollector struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	recs   []map[string]any
	posts  int
	status atomic.Int32 // HTTP status to answer; 0 means 200
}

func newTapTestCollector(t *testing.T) *tapTestCollector {
	c := &tapTestCollector{t: t}
	c.srv = httptest.NewServer(http.HandlerFunc(c.serve))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *tapTestCollector) serve(w http.ResponseWriter, r *http.Request) {
	var body io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			c.t.Errorf("bad gzip: %v", err)
			w.WriteHeader(400)
			return
		}
		body = zr
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		w.WriteHeader(400)
		return
	}
	if st := c.status.Load(); st != 0 {
		c.mu.Lock()
		c.posts++
		c.mu.Unlock()
		w.WriteHeader(int(st))
		return
	}
	var recs []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			c.t.Errorf("bad record line %q: %v", sc.Text(), err)
			continue
		}
		recs = append(recs, m)
	}
	if len(recs) > 0 {
		if got := r.Header.Get("X-Tap-Batch-First-Seq"); got != fmt.Sprint(seqOf(recs[0])) {
			c.t.Errorf("X-Tap-Batch-First-Seq %s, first record %d", got, seqOf(recs[0]))
		}
		if got := r.Header.Get("X-Tap-Batch-Last-Seq"); got != fmt.Sprint(seqOf(recs[len(recs)-1])) {
			c.t.Errorf("X-Tap-Batch-Last-Seq %s, last record %d", got, seqOf(recs[len(recs)-1]))
		}
	}
	if r.Header.Get("Content-Type") != "application/x-ndjson" || r.Header.Get("X-Tap-Instance") == "" {
		c.t.Errorf("bad headers: %v", r.Header)
	}
	c.mu.Lock()
	c.posts++
	c.recs = append(c.recs, recs...)
	c.mu.Unlock()
	w.WriteHeader(200)
}

func seqOf(m map[string]any) uint64 { return uint64(m["s"].(float64)) }

func (c *tapTestCollector) records() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]any(nil), c.recs...)
}

func (c *tapTestCollector) ofKind(kind string) []map[string]any {
	var out []map[string]any
	for _, r := range c.records() {
		if r["k"] == kind {
			out = append(out, r)
		}
	}
	return out
}

func (c *tapTestCollector) waitFor(t *testing.T, what string, cond func([]map[string]any) bool) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		recs := c.records()
		if cond(recs) {
			return recs
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; have %d records", what, len(recs))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func testTapConfig(sinkURL string) TrafficTapConfig {
	return TrafficTapConfig{
		Enabled:           true,
		SinkURL:           sinkURL,
		Instance:          "test-instance",
		FlushInterval:     TOMLDuration(10 * time.Millisecond),
		HeartbeatInterval: TOMLDuration(time.Hour),
		SinkTimeout:       TOMLDuration(time.Second),
		RetryBackoff:      TOMLDuration(5 * time.Millisecond),
		RetryMaxDuration:  TOMLDuration(2 * time.Second),
		RequestMethods:    []string{"*"},
		ClientAttempts:    true,
		PollerAttempts:    true,
		Consensus:         true,
	}
}

func newTestTap(t *testing.T, cfg TrafficTapConfig) *Tap {
	tap, err := NewTap(cfg)
	require.NoError(t, err)
	t.Cleanup(tap.Shutdown)
	return tap
}

func testAttemptEvent(tap *Tap, backend string) {
	obs := &tapAttemptObs{
		start:   time.Now(),
		readAt:  time.Now(),
		status:  200,
		reqBody: []byte(`{"jsonrpc":"2.0","method":"eth_chainId","params":[],"id":1}`),
		resBody: []byte(`{"jsonrpc":"2.0","result":"0xa","id":1}`),
	}
	tap.observeAttempt(context.Background(), backend, tapAttemptSrc{group: "g"}, obs, nil)
}

// requireSeqAccounting checks the core loss guarantee: every sequence number
// from 1 to the highest one seen is either delivered exactly once or inside
// exactly one gap range, gap counts match their ranges, and records arrive in
// sequence order.
func requireSeqAccounting(t *testing.T, recs []map[string]any) {
	t.Helper()
	covered := map[uint64]string{}
	var max uint64
	var prev uint64
	for _, r := range recs {
		s := seqOf(r)
		require.Greater(t, s, prev, "records out of sequence order")
		prev = s
		_, dup := covered[s]
		require.False(t, dup, "seq %d delivered twice", s)
		covered[s] = "delivered"
		if s > max {
			max = s
		}
		if r["k"] == "gap" {
			first, last := uint64(r["first_seq"].(float64)), uint64(r["last_seq"].(float64))
			dropped := uint64(r["dropped"].(float64))
			require.Equal(t, last-first+1, dropped, "gap count must match its range")
			var sum uint64
			for _, v := range r["reasons"].(map[string]any) {
				sum += uint64(v.(float64))
			}
			require.Equal(t, dropped, sum, "gap reasons must add up")
			for x := first; x <= last; x++ {
				_, dup := covered[x]
				require.False(t, dup, "seq %d both delivered and in a gap, or in two gaps", x)
				covered[x] = "gap"
				if x > max {
					max = x
				}
			}
		}
	}
	for x := uint64(1); x <= max; x++ {
		_, ok := covered[x]
		require.True(t, ok, "seq %d neither delivered nor reported in a gap", x)
	}
}

func TestTapQueueOverflowGap(t *testing.T) {
	c := newTapTestCollector(t)
	cfg := testTapConfig(c.srv.URL)
	cfg.QueueMaxRecords = 4
	tap := newTestTap(t, cfg)

	before := testutil.ToFloat64(tapDroppedQueueFull)
	// Not started yet: the queue holds 4, the other 6 are dropped.
	for i := 0; i < 10; i++ {
		testAttemptEvent(tap, fmt.Sprintf("b%d", i))
	}
	require.Equal(t, float64(6), testutil.ToFloat64(tapDroppedQueueFull)-before)
	tap.Start()

	recs := c.waitFor(t, "4 attempts", func(r []map[string]any) bool { return countKind(r, "attempt") == 4 })
	requireSeqAccounting(t, recs)
	gaps := c.ofKind("gap")
	require.Len(t, gaps, 1)
	g := gaps[0]
	require.EqualValues(t, 6, g["dropped"])
	require.EqualValues(t, 2, g["first_seq"]) // 1 is the start record
	require.EqualValues(t, 7, g["last_seq"])
	require.EqualValues(t, map[string]any{"queue_full": float64(6)}, g["reasons"])
	require.LessOrEqual(t, g["from_ns"].(float64), g["to_ns"].(float64))
	require.Equal(t, "start", recs[0]["k"])
	require.Equal(t, "gap", recs[1]["k"], "the gap precedes the next record")
}

func TestTapQueueByteBound(t *testing.T) {
	c := newTapTestCollector(t)
	cfg := testTapConfig(c.srv.URL)
	cfg.QueueMaxBytes = 2 * (tapEventOverhead + 200)
	tap := newTestTap(t, cfg)
	for i := 0; i < 5; i++ {
		testAttemptEvent(tap, "b") // ~100 body bytes + overhead each
	}
	require.Len(t, tap.events, 2)
	require.EqualValues(t, 3, tap.qDropped.Load())
	tap.Start()
	recs := c.waitFor(t, "2 attempts", func(r []map[string]any) bool { return countKind(r, "attempt") == 2 })
	requireSeqAccounting(t, recs)
	require.EqualValues(t, 3, c.ofKind("gap")[0]["dropped"])
	require.Zero(t, tap.queuedBytes.Load()) // fully released once drained
}

func countKind(recs []map[string]any, kind string) int {
	n := 0
	for _, r := range recs {
		if r["k"] == kind {
			n++
		}
	}
	return n
}

func TestTapSinkFailureGap(t *testing.T) {
	c := newTapTestCollector(t)
	c.status.Store(500)
	cfg := testTapConfig(c.srv.URL)
	cfg.RetryMaxAttempts = 2
	tap := newTestTap(t, cfg)
	tap.Start()

	for i := 0; i < 3; i++ {
		testAttemptEvent(tap, "b")
	}
	// Wait until the collector saw failed posts for at least one batch.
	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.posts >= 2
	}, 5*time.Second, 5*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	c.status.Store(0)
	for i := 0; i < 3; i++ {
		testAttemptEvent(tap, "after")
	}

	recs := c.waitFor(t, "records after recovery", func(r []map[string]any) bool {
		n := 0
		for _, x := range r {
			if x["backend"] == "after" {
				n++
			}
		}
		return n == 3
	})
	requireSeqAccounting(t, recs)
	gaps := c.ofKind("gap")
	require.NotEmpty(t, gaps)
	require.EqualValues(t, 1, gaps[0]["first_seq"], "the start record was in the lost batch")
	reasons := gaps[0]["reasons"].(map[string]any)
	require.Greater(t, reasons["sink"].(float64), float64(0))
	require.Equal(t, "gap", recs[0]["k"], "the first batch after recovery starts with the gap")
}

func TestTapSeqContiguousAcrossKinds(t *testing.T) {
	c := newTapTestCollector(t)
	tap := newTestTap(t, testTapConfig(c.srv.URL))
	tap.Start()

	ctx := context.WithValue(context.Background(), ContextKeyReqID, "rid") // nolint:staticcheck
	var tr *tapRequests
	require.True(t, tap.wantsRequest("eth_chainId"))
	tap.requestElem(&tr, ctx, 1, false, 0, "eth_chainId", json.RawMessage(`[]`))
	require.NotNil(t, tr)
	tr.answered(0, "g/b", time.Now())
	tap.emitRequests(tr, []*RPCRes{NewRPCRes(json.RawMessage("1"), "0xa")}, nil)
	testAttemptEvent(tap, "b")
	tap.observeConsensus("g", tapConsensusView{latest: 3, safe: 2, finalized: 1, healthy: []string{"b"}})
	testAttemptEvent(tap, "b")

	tap.Shutdown()
	recs := c.records()
	requireSeqAccounting(t, recs)
	var kinds []string
	for i, r := range recs {
		require.EqualValues(t, i+1, r["s"], "no gaps expected")
		require.EqualValues(t, 1, r["v"])
		require.Equal(t, "test-instance", r["i"])
		require.Equal(t, float64(tap.boot), r["b"])
		kinds = append(kinds, r["k"].(string))
	}
	require.Equal(t, []string{"start", "request", "attempt", "consensus", "attempt", "stop"}, kinds)
}

func TestTapCleanStopFlushes(t *testing.T) {
	c := newTapTestCollector(t)
	cfg := testTapConfig(c.srv.URL)
	cfg.FlushInterval = TOMLDuration(time.Hour) // only the stop can flush
	cfg.BatchMaxRecords = 1000
	tap := newTestTap(t, cfg)
	tap.Start()
	for i := 0; i < 50; i++ {
		testAttemptEvent(tap, "b")
	}
	tap.Shutdown()
	recs := c.records()
	require.Len(t, recs, 52)
	require.Equal(t, "stop", recs[len(recs)-1]["k"])
	requireSeqAccounting(t, recs)

	// Hooks after stop never block and are counted as drops.
	before := testutil.ToFloat64(tapDroppedQueueFull)
	for i := 0; i < tapDefaultQueueMaxRecords+1; i++ {
		testAttemptEvent(tap, "late")
	}
	require.Greater(t, testutil.ToFloat64(tapDroppedQueueFull), before)
}

func TestTapHeartbeats(t *testing.T) {
	c := newTapTestCollector(t)
	cfg := testTapConfig(c.srv.URL)
	cfg.HeartbeatInterval = TOMLDuration(30 * time.Millisecond)
	tap := newTestTap(t, cfg)
	tap.Start()
	recs := c.waitFor(t, "3 heartbeats", func(r []map[string]any) bool { return countKind(r, "heartbeat") >= 3 })
	requireSeqAccounting(t, recs)
	for _, r := range recs {
		if r["k"] == "heartbeat" {
			// v, k, i, b, s, t_ns and nothing else
			require.Len(t, r, 6)
		}
	}
}

func TestTapPanicIsContained(t *testing.T) {
	c := newTapTestCollector(t)
	tap := newTestTap(t, testTapConfig(c.srv.URL))
	tap.onEncode = func(ev *tapEvent) {
		if ev.backend == "boom" {
			panic("boom")
		}
	}
	before := testutil.ToFloat64(tapPanicsTotal)
	tap.Start()
	testAttemptEvent(tap, "ok1")
	testAttemptEvent(tap, "boom")
	testAttemptEvent(tap, "ok2")
	recs := c.waitFor(t, "ok2", func(r []map[string]any) bool {
		for _, x := range r {
			if x["backend"] == "ok2" {
				return true
			}
		}
		return false
	})
	require.Equal(t, float64(1), testutil.ToFloat64(tapPanicsTotal)-before)
	requireSeqAccounting(t, recs)
	gaps := c.ofKind("gap")
	require.Len(t, gaps, 1)
	require.EqualValues(t, map[string]any{"internal": float64(1)}, gaps[0]["reasons"])
}

func TestTapStartRecordHasNoSecrets(t *testing.T) {
	var raw bytes.Buffer
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Errorf("bad gzip: %v", err)
			return
		}
		b, _ := io.ReadAll(zr)
		mu.Lock()
		raw.Write(b)
		mu.Unlock()
	}))
	defer srv.Close()
	u := strings.Replace(srv.URL, "http://", "http://user:sekr3tpass@", 1) + "/ingest?token=sekr3ttoken"
	t.Setenv("TAP_TEST_SINK", u)
	cfg := testTapConfig("$TAP_TEST_SINK")
	tap := newTestTap(t, cfg)
	tap.Start()
	tap.Shutdown()

	mu.Lock()
	out := raw.String()
	mu.Unlock()
	require.Contains(t, out, `"k":"start"`)
	require.NotContains(t, out, "sekr3t")
	require.NotContains(t, out, srv.Listener.Addr().String())
	var start map[string]any
	require.NoError(t, json.Unmarshal([]byte(strings.SplitN(out, "\n", 2)[0]), &start))
	settings := start["tap"].(map[string]any)
	require.Equal(t, []any{"*"}, settings["request_methods"])
	require.Equal(t, "full", settings["params_mode"])
	require.Equal(t, "identity", settings["result_mode"])
	require.NotEmpty(t, start["version"])
}

func TestTapConfigValidation(t *testing.T) {
	ok := testTapConfig("http://collector.invalid/ingest")
	_, err := NewTap(ok)
	require.NoError(t, err)

	cases := map[string]func(c *TrafficTapConfig){
		"missing sink_url":   func(c *TrafficTapConfig) { c.SinkURL = "" },
		"relative sink_url":  func(c *TrafficTapConfig) { c.SinkURL = "/ingest" },
		"bad scheme":         func(c *TrafficTapConfig) { c.SinkURL = "ftp://x/y" },
		"missing env":        func(c *TrafficTapConfig) { c.SinkURL = "$TAP_DOES_NOT_EXIST" },
		"negative queue":     func(c *TrafficTapConfig) { c.QueueMaxRecords = -1 },
		"negative bytes":     func(c *TrafficTapConfig) { c.QueueMaxBytes = -1 },
		"negative flush":     func(c *TrafficTapConfig) { c.FlushInterval = TOMLDuration(-time.Second) },
		"negative attempts":  func(c *TrafficTapConfig) { c.RetryMaxAttempts = -1 },
		"bad params mode":    func(c *TrafficTapConfig) { c.ParamsMode = "partial" },
		"bad result mode":    func(c *TrafficTapConfig) { c.ResultMode = "hash" },
		"star with others":   func(c *TrafficTapConfig) { c.RequestMethods = []string{"*", "eth_call"} },
		"empty method name":  func(c *TrafficTapConfig) { c.RequestMethods = []string{""} },
		"negative body size": func(c *TrafficTapConfig) { c.MaxBodyBytes = -5 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := ok
			mutate(&cfg)
			_, err := NewTap(cfg)
			require.Error(t, err)
			require.True(t, strings.HasPrefix(err.Error(), "traffic_tap: "), err.Error())
			require.NotContains(t, err.Error(), "collector.invalid")
		})
	}

	tap, err := NewTap(TrafficTapConfig{Enabled: true, SinkURL: "https://collector.invalid/x"})
	require.NoError(t, err)
	require.Equal(t, tapDefaultQueueMaxRecords, tap.cfg.queueMaxRecords)
	require.Equal(t, tapDefaultMaxBodyBytes, tap.cfg.maxBodyBytes)
	require.Equal(t, tapBodyFull, tap.cfg.paramsMode)
	require.Equal(t, tapBodyIdentity, tap.cfg.resultMode)
	require.True(t, tap.cfg.gzip)
	require.NotEmpty(t, tap.cfg.instance) // the hostname
	require.False(t, tap.wantsRequests())
	require.False(t, tap.wantsAttempt(tapAttemptSrc{}))
	require.False(t, tap.wantsAttempt(tapAttemptSrc{poller: true}))
	require.False(t, tap.wantsConsensus())
}

func TestTapStartFailsOnInvalidConfig(t *testing.T) {
	config := &Config{
		Backends:          BackendsConfig{"b": {RPCURL: "http://127.0.0.1:1"}},
		BackendGroups:     BackendGroupsConfig{"g": {Backends: []string{"b"}}},
		RPCMethodMappings: map[string]string{"eth_chainId": "g"},
		TrafficTap:        TrafficTapConfig{Enabled: true, ParamsMode: "bogus", SinkURL: "http://x/y"},
	}
	_, _, err := Start(config)
	require.Error(t, err)
	require.Contains(t, err.Error(), "error creating traffic tap: traffic_tap: params_mode")
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return "0x" + hex.EncodeToString(sum[:])
}

func TestTapBodyModes(t *testing.T) {
	tap, err := NewTap(TrafficTapConfig{Enabled: true, SinkURL: "http://x/y", MaxBodyBytes: 64})
	require.NoError(t, err)
	digest := func(b string) string {
		return fmt.Sprintf(`{"$sha256":"%s","$bytes":%d}`, sha256Hex([]byte(b)), len(b))
	}
	block := `{"number":"0x10","hash":"0xabc","parentHash":"0xdef","timestamp":"0x5","transactions":["0x1","0x2"],"extra":"` + strings.Repeat("x", 80) + `"}`
	nonBlock := `{"from":"0x1","to":"0x2"}`
	long := `"` + strings.Repeat("a", 300) + `"`
	big := `[` + strings.Repeat(`"0x0000000000",`, 10) + `"x"]`

	cases := []struct {
		name  string
		mode  tapBodyMode
		in    string
		force bool
		want  string
	}{
		{"full small", tapBodyFull, `["0x1",false]`, false, `["0x1",false]`},
		{"full over cap", tapBodyFull, big, false, digest(big)},
		{"full trims whitespace", tapBodyFull, " [1] \n", false, `[1]`},
		{"identity block", tapBodyIdentity, block, false, `{"$block":{"number":"0x10","hash":"0xabc","parentHash":"0xdef","timestamp":"0x5"}}`},
		{"identity non-block", tapBodyIdentity, nonBlock, false, digest(nonBlock)},
		{"identity array", tapBodyIdentity, `["0x1"]`, false, digest(`["0x1"]`)},
		{"identity null", tapBodyIdentity, `null`, false, `null`},
		{"identity short string", tapBodyIdentity, `"0x1234"`, false, `"0x1234"`},
		{"identity number", tapBodyIdentity, `42`, false, `42`},
		{"identity bool", tapBodyIdentity, `false`, false, `false`},
		{"identity long string", tapBodyIdentity, long, false, digest(long)},
		{"full long string over cap", tapBodyFull, long, false, digest(long)},
		{"identity forced full", tapBodyIdentity, nonBlock, true, nonBlock},
		{"none", tapBodyNone, `"0x1"`, false, ``},
		{"none forced", tapBodyNone, nonBlock, true, ``},
		{"empty", tapBodyFull, ``, false, ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tap.renderRaw(tc.mode, json.RawMessage(tc.in), tc.force)
			require.Equal(t, tc.want, string(got))
		})
	}

	// Decoded values (request records): identity of a block map, digest of
	// what the client received otherwise.
	blk := map[string]any{"number": "0x10", "hash": "0xabc", "parentHash": "0xdef", "timestamp": "0x5", "miner": "0x9"}
	require.Equal(t, `{"$block":{"number":"0x10","hash":"0xabc","parentHash":"0xdef","timestamp":"0x5"}}`,
		string(tap.renderValue(tapBodyIdentity, blk, false)))
	headerOnly := map[string]any{"number": "0x10", "hash": "0xabc"}
	require.Equal(t, `{"$block":{"number":"0x10","hash":"0xabc"}}`, string(tap.renderValue(tapBodyIdentity, headerOnly, false)))
	m := map[string]any{"b": 1.0, "a": "x"}
	enc, _ := json.Marshal(m)
	require.Equal(t, digest(string(enc)), string(tap.renderValue(tapBodyIdentity, m, false)))
	require.Equal(t, `null`, string(tap.renderValue(tapBodyIdentity, nil, false)))
	require.Equal(t, `"0xa"`, string(tap.renderValue(tapBodyIdentity, "0xa", false)))
	require.Equal(t, digest(`[]`), string(tap.renderValue(tapBodyIdentity, json.RawMessage(`[]`), false)))
	require.Equal(t, `{"a":"x","b":1}`, string(tap.renderValue(tapBodyFull, m, false)))
	require.Nil(t, tap.renderValue(tapBodyNone, m, false))
}

func TestTapAttemptCalls(t *testing.T) {
	tap, err := NewTap(TrafficTapConfig{Enabled: true, SinkURL: "http://x/y"})
	require.NoError(t, err)
	reqBody := []byte(`[{"jsonrpc":"2.0","method":"eth_chainId","params":[],"id":1},{"jsonrpc":"2.0","method":"eth_getBlockByNumber","params":["0x10",false],"id":2},{"jsonrpc":"2.0","method":"eth_call","params":[{}],"id":3}]`)
	// Out of order, one error.
	resBody := []byte(`[{"jsonrpc":"2.0","id":2,"result":{"number":"0x10","hash":"0xabc"}},{"jsonrpc":"2.0","id":3,"error":{"code":3,"message":"reverted"}},{"jsonrpc":"2.0","id":1,"result":"0xa"}]`)
	calls := tap.attemptCalls(reqBody, resBody)
	require.Len(t, calls, 3)
	require.Equal(t, "eth_chainId", calls[0].Method)
	require.Equal(t, `"0xa"`, string(calls[0].Result))
	require.Equal(t, `["0x10",false]`, string(calls[1].Params))
	require.Equal(t, `{"$block":{"number":"0x10","hash":"0xabc"}}`, string(calls[1].Result))
	require.Equal(t, `{"code":3,"message":"reverted"}`, string(calls[2].Error))
	require.Nil(t, calls[2].Result)

	// A failed exchange still lists what was sent.
	calls = tap.attemptCalls([]byte(`{"jsonrpc":"2.0","method":"eth_sendRawTransaction","params":["0x01"],"id":"a"}`), nil)
	require.Len(t, calls, 1)
	require.Nil(t, calls[0].Result)
	require.Nil(t, calls[0].Error)

	// Submission results are always full.
	long := `"` + strings.Repeat("ab", 200) + `"`
	calls = tap.attemptCalls([]byte(`{"method":"eth_sendRawTransaction","params":[],"id":1}`), []byte(`{"id":1,"result":`+long+`}`))
	require.Equal(t, long, string(calls[0].Result))
}

func TestTapTxHashes(t *testing.T) {
	tx := types.NewTx(&types.LegacyTx{Nonce: 7, To: &common.Address{1}, Gas: 21000})
	bin, err := tx.MarshalBinary()
	require.NoError(t, err)
	rawHex := "0x" + hex.EncodeToString(bin)
	params, _ := json.Marshal([]any{rawHex})

	h, hs := tapTxHashes("eth_sendRawTransaction", params)
	require.Equal(t, tx.Hash().Hex(), h)
	require.Nil(t, hs)

	params, _ = json.Marshal([]any{rawHex, map[string]any{}})
	h, _ = tapTxHashes("eth_sendRawTransactionConditional", params)
	require.Equal(t, tx.Hash().Hex(), h)

	params, _ = json.Marshal([]any{map[string]any{"txs": []string{rawHex, rawHex}}})
	h, hs = tapTxHashes("eth_sendBundle", params)
	require.Empty(t, h)
	require.Equal(t, []string{tx.Hash().Hex(), tx.Hash().Hex()}, hs)

	h, hs = tapTxHashes("eth_sendRawTransaction", json.RawMessage(`["0xzz"]`))
	require.Empty(t, h)
	require.Nil(t, hs)
}

// TestTapRequestRecordFields covers the request record built from the HTTP
// hooks, including the original params, batch position and tx outcome.
func TestTapRequestRecordFields(t *testing.T) {
	c := newTapTestCollector(t)
	tap := newTestTap(t, testTapConfig(c.srv.URL))
	tap.Start()

	recv := time.Now().Add(-time.Millisecond)
	ctx := context.WithValue(context.Background(), ContextKeyReqID, "rid")         // nolint:staticcheck
	ctx = context.WithValue(ctx, ContextKeyAuth, "alias1")                         // nolint:staticcheck
	ctx = context.WithValue(ctx, ContextKeyReqReceivedAt, recv)                    // nolint:staticcheck
	ctx = context.WithValue(ctx, ContextKeyClientIP, "203.0.113.9")                // nolint:staticcheck
	ctx = context.WithValue(ctx, ContextKeyXForwardedFor, "203.0.113.9, 10.0.0.1") // nolint:staticcheck
	var tr *tapRequests
	req := &RPCReq{JSONRPC: "2.0", Method: "eth_getBlockByNumber", Params: json.RawMessage(`["latest",false]`), ID: json.RawMessage("1")}
	e0 := tap.requestElem(&tr, ctx, 2, true, 0, req.Method, req.Params)
	// The rewriter assigns a new slice; the record must keep the original.
	req.Params = json.RawMessage(`["0x101",false]`)
	e0.forwarded = true
	tr.answered(0, "g/b", time.Now())
	e1 := tap.requestElem(&tr, ctx, 2, true, 1, "eth_sendRawTransaction", json.RawMessage(`["0xzz"]`))
	e1.reject(tapRejectDecode)
	tr.answered(1, BackendProxyd, time.Now())
	tap.emitRequests(tr, []*RPCRes{
		NewRPCRes(json.RawMessage("1"), map[string]any{"number": "0x101", "hash": "0xh"}),
		NewRPCErrorRes(json.RawMessage("2"), ErrInvalidParams("bad tx")),
	}, nil)
	tap.Shutdown()

	reqs := c.ofKind("request")
	require.Len(t, reqs, 2)
	r0, r1 := reqs[0], reqs[1]
	require.Equal(t, []any{"latest", false}, r0["params"])
	require.Equal(t, map[string]any{"n": float64(2), "idx": float64(0)}, r0["batch"])
	require.Equal(t, "alias1", r0["auth"])
	require.Equal(t, "rid", r0["req_id"])
	require.Equal(t, "http", r0["transport"])
	require.Equal(t, "g/b", r0["served_by"])
	require.Equal(t, float64(recv.UnixNano()), r0["recv_ns"])
	require.GreaterOrEqual(t, r0["done_ns"].(float64), r0["recv_ns"].(float64))
	require.Equal(t, map[string]any{"$block": map[string]any{"number": "0x101", "hash": "0xh"}}, r0["result"])
	require.NotContains(t, r0, "tx")
	require.NotContains(t, r0, "error")

	require.Equal(t, "proxyd", r1["served_by"])
	require.Equal(t, map[string]any{"code": float64(-32602), "message": "bad tx"}, r1["error"])
	require.Equal(t, map[string]any{"outcome": "rejected", "reject": "decode: bad tx"}, r1["tx"])

	// Nothing identifying the client beyond the alias.
	for _, r := range c.records() {
		b, _ := json.Marshal(r)
		require.NotContains(t, string(b), "203.0.113.9")
		require.NotContains(t, string(b), "10.0.0.1")
	}
}

func TestTapNilIsDisabled(t *testing.T) {
	var tap *Tap
	require.False(t, tap.wantsRequests())
	require.False(t, tap.wantsRequest("eth_call"))
	require.False(t, tap.wantsAttempt(tapAttemptSrc{poller: true}))
	require.False(t, tap.wantsConsensus())
	var e *tapReqElem
	e.reject("x") // must not panic
	tap.Start()
	tap.Shutdown()
}

// The backend attempt hook end to end against a real HTTP backend, including
// a transport failure.
func TestTapBackendAttemptHook(t *testing.T) {
	c := newTapTestCollector(t)
	cfg := testTapConfig(c.srv.URL)
	cfg.PollerAttempts = false
	tap := newTestTap(t, cfg)
	tap.Start()

	backendSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0xa"}`))
	}))
	defer backendSrv.Close()
	be := NewBackend("b1", backendSrv.URL, "", nil, WithProxydIP("127.0.0.1"))
	be.tap = tap

	ctx := context.WithValue(context.Background(), ContextKeyReqID, "rid") // nolint:staticcheck
	res, err := be.forward(ctx, []*RPCReq{{JSONRPC: "2.0", Method: "eth_chainId", ID: json.RawMessage("1")}}, false, RPCRequestSourceHTTP, tapAttemptSrc{group: "g1"})
	require.NoError(t, err)
	require.Equal(t, "0xa", res[0].Result)

	// Poller calls are off in this config: not recorded.
	var pres RPCRes
	require.NoError(t, be.forwardRPC(ctx, tapAttemptSrc{group: "g1", poller: true}, &pres, "67", "eth_chainId"))

	dead := NewBackend("dead", "http://127.0.0.1:1", "", nil, WithProxydIP("127.0.0.1"), WithMaxRetries(0))
	dead.tap = tap
	_, err = dead.forward(ctx, []*RPCReq{{JSONRPC: "2.0", Method: "eth_chainId", ID: json.RawMessage("1")}}, false, RPCRequestSourceHTTP, tapAttemptSrc{group: "g1"})
	require.Error(t, err)

	tap.Shutdown()
	atts := c.ofKind("attempt")
	require.Len(t, atts, 2)
	a := atts[0]
	require.Equal(t, "b1", a["backend"])
	require.Equal(t, "g1", a["group"])
	require.Equal(t, "client", a["source"])
	require.Equal(t, "rid", a["req_id"])
	require.EqualValues(t, 200, a["http_status"])
	// params as sent: RPCReq encodes absent params as null.
	require.Equal(t, []any{map[string]any{"method": "eth_chainId", "params": nil, "result": "0xa"}}, a["calls"])
	require.Greater(t, a["dur_ns"].(float64), float64(0))
	require.NotContains(t, a, "err")

	d := atts[1]
	require.Equal(t, "dead", d["backend"])
	require.EqualValues(t, 0, d["http_status"])
	require.NotEmpty(t, d["err"])
	require.Len(t, d["calls"], 1)
}

func TestTapStartRecordFirstEvenWithQueuedEvents(t *testing.T) {
	c := newTapTestCollector(t)
	tap := newTestTap(t, testTapConfig(c.srv.URL))
	testAttemptEvent(tap, "early")
	tap.Start()
	recs := c.waitFor(t, "attempt", func(r []map[string]any) bool { return countKind(r, "attempt") == 1 })
	require.Equal(t, "start", recs[0]["k"])
	require.EqualValues(t, 1, recs[0]["s"])
}
