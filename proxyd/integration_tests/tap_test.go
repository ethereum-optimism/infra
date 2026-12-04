package integration_tests

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum-optimism/infra/proxyd"
	ms "github.com/ethereum-optimism/infra/proxyd/tools/mockserver/handler"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// tapCollector is an HTTP collector for the traffic tap. It can accept, fail
// with a status code, or hang.
type tapCollector struct {
	t       *testing.T
	srv     *httptest.Server
	mu      sync.Mutex
	recs    []map[string]any
	mode    string // "ok", "fail", "hang"
	release chan struct{}
}

func newTapCollector(t *testing.T) *tapCollector {
	c := &tapCollector{t: t, mode: "ok", release: make(chan struct{})}
	c.srv = httptest.NewServer(http.HandlerFunc(c.serve))
	require.NoError(t, os.Setenv("TAP_SINK_URL", c.srv.URL+"/ingest"))
	return c
}

func (c *tapCollector) Close() {
	c.setMode("ok")
	c.srv.Close()
}

func (c *tapCollector) setMode(mode string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mode == "hang" && mode != "hang" {
		close(c.release)
		c.release = make(chan struct{})
	}
	c.mode = mode
}

func (c *tapCollector) serve(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	mode, release := c.mode, c.release
	c.mu.Unlock()
	switch mode {
	case "hang":
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	case "fail":
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	var body io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			c.t.Errorf("collector: bad gzip: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body = zr
	}
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	var recs []map[string]any
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			c.t.Errorf("collector: bad line %q: %v", sc.Text(), err)
			continue
		}
		recs = append(recs, m)
	}
	c.mu.Lock()
	c.recs = append(c.recs, recs...)
	c.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (c *tapCollector) records() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]any(nil), c.recs...)
}

func (c *tapCollector) waitFor(t *testing.T, what string, cond func(recs []map[string]any) bool) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		recs := c.records()
		if cond(recs) {
			return recs
		}
		if time.Now().After(deadline) {
			b, _ := json.Marshal(recs)
			t.Fatalf("timed out waiting for %s; records: %s", what, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func tapFilter(recs []map[string]any, kind string, match map[string]any) []map[string]any {
	var out []map[string]any
	for _, r := range recs {
		if r["k"] != kind {
			continue
		}
		ok := true
		for k, v := range match {
			if r[k] != v {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, r)
		}
	}
	return out
}

func countTap(kind string, match map[string]any) func([]map[string]any) int {
	return func(recs []map[string]any) int { return len(tapFilter(recs, kind, match)) }
}

func txHash(t *testing.T, rawHex string) string {
	var data hexutil.Bytes
	require.NoError(t, data.UnmarshalText([]byte(rawHex)))
	tx := new(types.Transaction)
	require.NoError(t, tx.UnmarshalBinary(data))
	return tx.Hash().Hex()
}

// requireTapSeqAccounting checks that every sequence number up to the highest
// seen is delivered exactly once or reported in exactly one gap.
func requireTapSeqAccounting(t *testing.T, recs []map[string]any) {
	t.Helper()
	covered := map[uint64]bool{}
	var max uint64
	for _, r := range recs {
		s := uint64(r["s"].(float64))
		require.False(t, covered[s], "seq %d twice", s)
		covered[s] = true
		if s > max {
			max = s
		}
		if r["k"] == "gap" {
			first, last := uint64(r["first_seq"].(float64)), uint64(r["last_seq"].(float64))
			require.EqualValues(t, last-first+1, r["dropped"])
			for x := first; x <= last; x++ {
				require.False(t, covered[x], "seq %d delivered and in a gap", x)
				covered[x] = true
			}
			if last > max {
				max = last
			}
		}
	}
	for x := uint64(1); x <= max; x++ {
		require.True(t, covered[x], "seq %d unaccounted for", x)
	}
}

func TestTrafficTapMulticallSendRawTransaction(t *testing.T) {
	collector := newTapCollector(t)
	defer collector.Close()

	node1 := NewMockBackend(SingleResponseHandler(200, txAccepted))
	defer node1.Close()
	node2 := NewMockBackend(SingleResponseHandler(200, txAccepted))
	defer node2.Close()
	// node3 answers well after the client has its response.
	node3 := NewMockBackend(SingleResponseHandlerWithSleep(200, txAccepted, 300*time.Millisecond))
	defer node3.Close()
	require.NoError(t, os.Setenv("NODE1_URL", node1.URL()))
	require.NoError(t, os.Setenv("NODE2_URL", node2.URL()))
	require.NoError(t, os.Setenv("NODE3_URL", node3.URL()))

	_, shutdown, err := proxyd.Start(ReadConfig("tap_multicall"))
	require.NoError(t, err)
	defer shutdown()

	client := NewProxydClient("http://127.0.0.1:8545")
	start := time.Now()
	res, code, err := client.SendRPC("eth_sendRawTransaction", []interface{}{txHex1})
	require.NoError(t, err)
	require.Equal(t, 200, code)
	var rpcRes proxyd.RPCRes
	require.NoError(t, json.Unmarshal(res, &rpcRes))
	require.Equal(t, "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef", rpcRes.Result)
	require.Less(t, time.Since(start), 300*time.Millisecond, "the client must not wait for the slow leg")

	recs := collector.waitFor(t, "1 request and 3 attempts", func(r []map[string]any) bool {
		return countTap("request", nil)(r) == 1 && countTap("attempt", nil)(r) == 3
	})
	req := tapFilter(recs, "request", nil)[0]
	require.Equal(t, "eth_sendRawTransaction", req["method"])
	require.Equal(t, []any{txHex1}, req["params"])
	require.Equal(t, "http", req["transport"])
	require.Equal(t, "", req["auth"])
	require.True(t, strings.HasPrefix(req["served_by"].(string), "node/node"), req["served_by"])
	require.Equal(t, "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef", req["result"])
	require.Equal(t, map[string]any{"hash": txHash(t, txHex1), "outcome": "forwarded"}, req["tx"])
	require.NotContains(t, req, "batch")

	var backends []string
	for _, a := range tapFilter(recs, "attempt", nil) {
		backends = append(backends, a["backend"].(string))
		require.Equal(t, "node", a["group"])
		require.Equal(t, "client", a["source"])
		require.Equal(t, req["req_id"], a["req_id"])
		require.EqualValues(t, 200, a["http_status"])
		calls := a["calls"].([]any)
		require.Len(t, calls, 1)
		require.Equal(t, "eth_sendRawTransaction", calls[0].(map[string]any)["method"])
		require.Equal(t, []any{txHex1}, calls[0].(map[string]any)["params"])
		if a["backend"] == "node3" {
			require.GreaterOrEqual(t, a["dur_ns"].(float64), float64(300*time.Millisecond))
		}
	}
	sort.Strings(backends)
	require.Equal(t, []string{"node1", "node2", "node3"}, backends)
	requireTapSeqAccounting(t, recs)
}

func setupTapConsensus(t *testing.T, configName string) (*proxyd.BackendGroup, map[string]*ms.MockedHandler, func()) {
	node1 := NewMockBackend(nil)
	node2 := NewMockBackend(nil)
	dir, err := os.Getwd()
	require.NoError(t, err)
	responses := path.Join(dir, "testdata/consensus_responses.yml")
	h1 := &ms.MockedHandler{Overrides: []*ms.MethodTemplate{}, Autoload: true, AutoloadFile: responses}
	h2 := &ms.MockedHandler{Overrides: []*ms.MethodTemplate{}, Autoload: true, AutoloadFile: responses}
	node1.SetHandler(http.HandlerFunc(h1.Handler))
	node2.SetHandler(http.HandlerFunc(h2.Handler))
	require.NoError(t, os.Setenv("NODE1_URL", node1.URL()))
	require.NoError(t, os.Setenv("NODE2_URL", node2.URL()))

	svr, shutdown, err := proxyd.Start(ReadConfig(configName))
	require.NoError(t, err)
	bg := svr.BackendGroups["node"]
	require.NotNil(t, bg.Consensus)
	return bg, map[string]*ms.MockedHandler{"node1": h1, "node2": h2}, func() {
		shutdown()
		node1.Close()
		node2.Close()
	}
}

func TestTrafficTapConsensusRecordsOriginalAndRewrittenParams(t *testing.T) {
	collector := newTapCollector(t)
	defer collector.Close()
	bg, _, shutdown := setupTapConsensus(t, "tap_consensus")
	defer shutdown()
	updateConsensus(bg)
	require.Equal(t, "0x101", bg.Consensus.GetLatestBlockNumber().String())

	client := NewProxydClient("http://127.0.0.1:8545")
	_, code, err := client.SendRPC("eth_getBlockByNumber", []interface{}{"latest", false})
	require.NoError(t, err)
	require.Equal(t, 200, code)
	// Answered by proxyd from consensus state: no backend exchange.
	_, code, err = client.SendRPC("eth_blockNumber", nil)
	require.NoError(t, err)
	require.Equal(t, 200, code)

	recs := collector.waitFor(t, "2 requests", func(r []map[string]any) bool { return countTap("request", nil)(r) == 2 })

	cons := tapFilter(recs, "consensus", nil)
	require.Len(t, cons, 1)
	require.Equal(t, "node", cons[0]["group"])
	require.EqualValues(t, 0x101, cons[0]["latest"])
	require.EqualValues(t, 0xe1, cons[0]["safe"])
	require.EqualValues(t, 0xc1, cons[0]["finalized"])
	require.Equal(t, "hash_0x101", cons[0]["latest_hash"])
	require.Equal(t, []any{"node1", "node2"}, cons[0]["healthy"])

	// This config records client attempts only; the poller's are not recorded.
	require.Empty(t, tapFilter(recs, "attempt", map[string]any{"source": "poller"}))

	getBlock := tapFilter(recs, "request", map[string]any{"method": "eth_getBlockByNumber"})
	require.Len(t, getBlock, 1)
	require.Equal(t, []any{"latest", false}, getBlock[0]["params"], "request records keep the client's params")
	require.Equal(t, map[string]any{"$block": map[string]any{"number": "0x101", "hash": "hash_0x101"}}, getBlock[0]["result"])

	atts := tapFilter(recs, "attempt", map[string]any{"req_id": getBlock[0]["req_id"]})
	require.Len(t, atts, 1)
	call := atts[0]["calls"].([]any)[0].(map[string]any)
	require.Equal(t, []any{"0x101", false}, call["params"], "attempt records carry the rewritten params")
	require.Equal(t, "node", atts[0]["group"])

	blockNumber := tapFilter(recs, "request", map[string]any{"method": "eth_blockNumber"})
	require.Len(t, blockNumber, 1)
	require.Equal(t, "proxyd", blockNumber[0]["served_by"])
	require.Equal(t, "0x101", blockNumber[0]["result"])
	require.Empty(t, tapFilter(recs, "attempt", map[string]any{"req_id": blockNumber[0]["req_id"]}))
	requireTapSeqAccounting(t, recs)
}

// The first deployment's configuration: poller attempts and consensus
// changes only, nothing for client traffic.
func TestTrafficTapPollerOnly(t *testing.T) {
	collector := newTapCollector(t)
	defer collector.Close()
	bg, handlers, shutdown := setupTapConsensus(t, "tap_poller")
	defer shutdown()

	updateConsensus(bg)
	recs := collector.waitFor(t, "first consensus record", func(r []map[string]any) bool { return countTap("consensus", nil)(r) == 1 })
	pollerAtts := tapFilter(recs, "attempt", map[string]any{"source": "poller"})
	require.NotEmpty(t, pollerAtts)
	methods := map[string]bool{}
	for _, a := range pollerAtts {
		require.Equal(t, "node", a["group"])
		require.Equal(t, "", a["req_id"])
		require.EqualValues(t, 200, a["http_status"])
		call := a["calls"].([]any)[0].(map[string]any)
		m := call["method"].(string)
		methods[m] = true
		switch m {
		case "net_peerCount":
			require.Equal(t, "0x10", call["result"])
		case "eth_syncing":
			require.Equal(t, false, call["result"])
		case "eth_getBlockByNumber":
			// Blocks are recorded by identity.
			blk := call["result"].(map[string]any)["$block"].(map[string]any)
			require.NotEmpty(t, blk["hash"])
		}
	}
	require.True(t, methods["net_peerCount"] && methods["eth_syncing"] && methods["eth_getBlockByNumber"], methods)

	// Client traffic is not recorded at all.
	client := NewProxydClient("http://127.0.0.1:8545")
	for i := 0; i < 3; i++ {
		_, code, err := client.SendRPC("eth_getBlockByNumber", []interface{}{"latest", false})
		require.NoError(t, err)
		require.Equal(t, 200, code)
		_, code, err = client.SendRPC("eth_getBlockByNumber", []interface{}{"0x101", false})
		require.NoError(t, err)
		require.Equal(t, 200, code)
	}

	// An unchanged view is not recorded again.
	n := len(pollerAtts)
	updateConsensus(bg)
	recs = collector.waitFor(t, "second poll's attempts", func(r []map[string]any) bool {
		return countTap("attempt", map[string]any{"source": "poller"})(r) >= 2*n
	})
	require.Len(t, tapFilter(recs, "consensus", nil), 1)

	// The head moves: one new consensus record.
	for _, h := range handlers {
		h.AddOverride(&ms.MethodTemplate{Method: "eth_getBlockByNumber", Block: "latest", Response: buildResponse(map[string]string{"number": "0x102", "hash": "hash_0x102"})})
	}
	updateConsensus(bg)
	recs = collector.waitFor(t, "second consensus record", func(r []map[string]any) bool { return countTap("consensus", nil)(r) == 2 })
	cons := tapFilter(recs, "consensus", nil)
	require.EqualValues(t, 0x101, cons[0]["latest"])
	require.EqualValues(t, 0x102, cons[1]["latest"])
	require.Equal(t, "hash_0x102", cons[1]["latest_hash"])

	// The client calls were made before the later polls, and the tap keeps
	// queue order, so had they been recorded they would be here by now.
	require.Empty(t, tapFilter(recs, "request", nil))
	require.Empty(t, tapFilter(recs, "attempt", map[string]any{"source": "client"}))
	requireTapSeqAccounting(t, recs)
}

func TestTrafficTapCacheHit(t *testing.T) {
	collector := newTapCollector(t)
	defer collector.Close()
	hdlr := NewBatchRPCResponseRouter()
	hdlr.SetRoute("eth_chainId", "999", "0x420")
	backend := NewMockBackend(hdlr)
	defer backend.Close()
	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", backend.URL()))

	_, shutdown, err := proxyd.Start(ReadConfig("tap_cache"))
	require.NoError(t, err)
	defer shutdown()

	client := NewProxydClient("http://127.0.0.1:8545")
	for i := 0; i < 2; i++ {
		res, _, err := client.SendRPC("eth_chainId", nil)
		require.NoError(t, err)
		RequireEqualJSON(t, []byte(`{"jsonrpc":"2.0","result":"0x420","id":999}`), res)
	}
	require.Equal(t, 1, countRequests(backend, "eth_chainId"))

	recs := collector.waitFor(t, "2 requests", func(r []map[string]any) bool { return countTap("request", nil)(r) == 2 })
	reqs := tapFilter(recs, "request", nil)
	require.Equal(t, "main/good", reqs[0]["served_by"])
	require.Equal(t, "cache", reqs[1]["served_by"])
	require.Equal(t, "0x420", reqs[1]["result"])
	require.Len(t, tapFilter(recs, "attempt", nil), 1)
	require.Empty(t, tapFilter(recs, "attempt", map[string]any{"req_id": reqs[1]["req_id"]}))
}

func TestTrafficTapFilterRejection(t *testing.T) {
	collector := newTapCollector(t)
	defer collector.Close()
	backend := NewMockBackend(SingleResponseHandler(200, dummyRes))
	defer backend.Close()
	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", backend.URL()))

	_, shutdown, err := proxyd.Start(ReadConfig("tap_sender_rate_limit"))
	require.NoError(t, err)
	defer shutdown()

	client := NewProxydClient("http://127.0.0.1:8545")
	_, code, err := client.SendRPC("eth_sendRawTransaction", []interface{}{txHex1})
	require.NoError(t, err)
	require.Equal(t, 200, code)
	res, code, err := client.SendRPC("eth_sendRawTransaction", []interface{}{txHex1})
	require.NoError(t, err)
	require.Equal(t, 429, code)
	RequireEqualJSON(t, []byte(`{"error":{"code":-32017,"message":"sender is over rate limit"},"id":999,"jsonrpc":"2.0"}`), res)
	_, code, err = client.SendRPC("eth_sendRawTransaction", []interface{}{"0x1234"})
	require.NoError(t, err)
	require.Equal(t, 400, code)

	recs := collector.waitFor(t, "3 requests", func(r []map[string]any) bool { return countTap("request", nil)(r) == 3 })
	reqs := tapFilter(recs, "request", nil)
	hash := txHash(t, txHex1)
	require.Equal(t, map[string]any{"hash": hash, "outcome": "forwarded"}, reqs[0]["tx"])
	require.Equal(t, "main/good", reqs[0]["served_by"])

	require.Equal(t, map[string]any{"hash": hash, "outcome": "rejected", "reject": "sender_rate_limit: sender is over rate limit"}, reqs[1]["tx"])
	require.Equal(t, "proxyd", reqs[1]["served_by"])
	require.Equal(t, map[string]any{"code": float64(-32017), "message": "sender is over rate limit"}, reqs[1]["error"])
	require.Empty(t, tapFilter(recs, "attempt", map[string]any{"req_id": reqs[1]["req_id"]}))

	tx := reqs[2]["tx"].(map[string]any)
	require.Equal(t, "rejected", tx["outcome"])
	require.NotContains(t, tx, "hash", "an undecodable payload has no hash")
	require.True(t, strings.HasPrefix(tx["reject"].(string), "decode: "), tx["reject"])
}

func TestTrafficTapBatchRequest(t *testing.T) {
	collector := newTapCollector(t)
	defer collector.Close()
	hdlr := NewBatchRPCResponseRouter()
	hdlr.SetRoute("eth_chainId", "1", "0x420")
	hdlr.SetRoute("net_version", "2", "0x1")
	hdlr.SetRoute("eth_chainId", "3", "0x420")
	backend := NewMockBackend(hdlr)
	defer backend.Close()
	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", backend.URL()))

	_, shutdown, err := proxyd.Start(ReadConfig("tap_basic"))
	require.NoError(t, err)
	defer shutdown()

	client := NewProxydClient("http://127.0.0.1:8545")
	_, code, err := client.SendBatchRPC(
		NewRPCReq("1", "eth_chainId", nil),
		NewRPCReq("2", "net_version", nil),
		NewRPCReq("3", "eth_chainId", nil),
	)
	require.NoError(t, err)
	require.Equal(t, 200, code)

	recs := collector.waitFor(t, "3 requests and 1 attempt", func(r []map[string]any) bool {
		return countTap("request", nil)(r) == 3 && countTap("attempt", nil)(r) == 1
	})
	reqs := tapFilter(recs, "request", nil)
	for i, r := range reqs {
		require.Equal(t, map[string]any{"n": float64(3), "idx": float64(i)}, r["batch"])
		require.Equal(t, reqs[0]["req_id"], r["req_id"])
		require.Equal(t, "main/good", r["served_by"])
	}
	require.Equal(t, []string{"eth_chainId", "net_version", "eth_chainId"},
		[]string{reqs[0]["method"].(string), reqs[1]["method"].(string), reqs[2]["method"].(string)})
	require.Equal(t, "0x1", reqs[1]["result"])
	att := tapFilter(recs, "attempt", nil)[0]
	require.Len(t, att["calls"], 3, "one upstream batch, one call per element")
}

func TestTrafficTapWebSocketTransaction(t *testing.T) {
	collector := newTapCollector(t)
	defer collector.Close()
	wsBackend := NewMockWSBackend(nil, nil, nil)
	defer wsBackend.Close()
	httpBackend := NewMockBackend(SingleResponseHandler(200, txAccepted))
	defer httpBackend.Close()
	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", httpBackend.URL()))

	config := ReadConfig("tap_basic")
	config.Server.RPCPort = 0
	config.Server.WSPort = 8546
	config.WSBackendGroup = "main"
	config.WSMethodWhitelist = []string{"eth_sendRawTransaction"}
	config.Backends["good"].WSURL = wsBackend.URL()
	_, shutdown, err := proxyd.Start(config)
	require.NoError(t, err)
	defer shutdown()

	received := make(chan []byte, 1)
	client, err := NewProxydWSClient("ws://127.0.0.1:8546", func(msgType int, data []byte) { received <- data }, nil)
	require.NoError(t, err)
	defer client.HardClose()

	msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":"eth_sendRawTransaction","params":["%s"]}`, txHex1)
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(msg)))
	select {
	case data := <-received:
		require.Contains(t, string(data), "0x1234567890abcdef")
	case <-time.After(5 * time.Second):
		t.Fatal("no WS response")
	}

	recs := collector.waitFor(t, "ws request and attempt", func(r []map[string]any) bool {
		return countTap("request", nil)(r) == 1 && countTap("attempt", nil)(r) == 1
	})
	req := tapFilter(recs, "request", nil)[0]
	require.Equal(t, "ws", req["transport"])
	require.Equal(t, "eth_sendRawTransaction", req["method"])
	require.Equal(t, []any{txHex1}, req["params"])
	require.Equal(t, "main/good", req["served_by"])
	require.Equal(t, map[string]any{"hash": txHash(t, txHex1), "outcome": "forwarded"}, req["tx"])
	require.LessOrEqual(t, req["recv_ns"].(float64), req["done_ns"].(float64))
	att := tapFilter(recs, "attempt", nil)[0]
	require.Equal(t, req["req_id"], att["req_id"])
	require.Equal(t, "main", att["group"])
}

// A collector that hangs, then fails, must not change any client response or
// add latency; once it recovers, the loss is reported in gap records.
func TestTrafficTapCollectorFailureDoesNotAffectClients(t *testing.T) {
	collector := newTapCollector(t)
	defer collector.Close()
	hdlr := NewBatchRPCResponseRouter()
	hdlr.SetFallbackRoute("eth_chainId", "0x420")
	backend := NewMockBackend(hdlr)
	defer backend.Close()
	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", backend.URL()))

	_, shutdown, err := proxyd.Start(ReadConfig("tap_collector_failure"))
	require.NoError(t, err)
	defer shutdown()
	client := NewProxydClient("http://127.0.0.1:8545")

	// measure sends requests for d, checks every answer, and returns how many
	// it sent and the slowest.
	measure := func(phase string, d time.Duration) (int, time.Duration) {
		var worst, total time.Duration
		n := 0
		for phaseStart := time.Now(); time.Since(phaseStart) < d; n++ {
			start := time.Now()
			res, code, err := client.SendRPC("eth_chainId", nil)
			took := time.Since(start)
			require.NoError(t, err)
			require.Equal(t, 200, code)
			RequireEqualJSON(t, []byte(`{"jsonrpc":"2.0","result":"0x420","id":999}`), res)
			total += took
			if took > worst {
				worst = took
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Logf("%s: %d requests, mean %s, worst %s", phase, n, total/time.Duration(n), worst)
		return n, worst
	}

	// Healthy collector first, for reference.
	healthyN, _ := measure("collector healthy", 300*time.Millisecond)
	collector.waitFor(t, "healthy records", func(r []map[string]any) bool { return countTap("request", nil)(r) == healthyN })

	// sink_timeout is 500ms with 3 attempts: a hanging collector holds each
	// batch for about 1.5s, during which the 64-record queue overflows.
	collector.setMode("hang")
	_, worst := measure("collector hanging", 2*time.Second)
	require.Less(t, worst, 250*time.Millisecond, "a hanging collector must not delay clients")

	collector.setMode("fail")
	_, worst = measure("collector answering 500", time.Second)
	require.Less(t, worst, 250*time.Millisecond, "a failing collector must not delay clients")

	collector.setMode("ok")
	time.Sleep(200 * time.Millisecond) // let the tap finish the batch it was retrying
	recoveredN, _ := measure("collector recovered", 300*time.Millisecond)
	recs := collector.waitFor(t, "gap records for the lost data", func(r []map[string]any) bool {
		var sink, queue float64
		for _, g := range tapFilter(r, "gap", nil) {
			reasons := g["reasons"].(map[string]any)
			if v, ok := reasons["sink"]; ok {
				sink += v.(float64)
			}
			if v, ok := reasons["queue_full"]; ok {
				queue += v.(float64)
			}
		}
		return sink > 0 && queue > 0 && countTap("request", nil)(r) >= healthyN+recoveredN
	})
	requireTapSeqAccounting(t, recs)
}
