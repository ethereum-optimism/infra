package proxyd

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

const (
	multicallAlreadyKnown = `{"jsonrpc":"2.0","error":{"code":-32000,"message":"already known"},"id":1}`
	multicallTxAccepted   = `{"jsonrpc":"2.0","result":"0x1234","id":1}`
)

type multicallTestServer struct {
	*httptest.Server
	hits atomic.Int32
	done atomic.Int32
}

func newMulticallTestServer(t *testing.T, delay time.Duration, status int, body string) *multicallTestServer {
	s := &multicallTestServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		time.Sleep(delay)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
		s.done.Add(1)
	}))
	t.Cleanup(s.Close)
	return s
}

func newMulticallTestGroup(timeout time.Duration, servers map[string]*multicallTestServer, order ...string) *BackendGroup {
	backends := make([]*Backend, 0, len(order))
	for _, name := range order {
		backends = append(backends, NewBackend(name, servers[name].URL, "", semaphore.NewWeighted(100)))
	}
	return &BackendGroup{
		Name:                   "group",
		Backends:               backends,
		multicallRPCErrorCheck: true,
		multicallTimeout:       timeout,
	}
}

func makeUnhealthy(be *Backend) {
	for i := 0; i < 10; i++ {
		be.networkRequestsSlidingWindow.Incr()
		be.intermittentErrorsSlidingWindow.Incr()
	}
}

func multicallSendTx(bg *BackendGroup) (*BackendGroupRPCResponse, time.Duration) {
	req := []*RPCReq{{ID: []byte("1"), Method: "eth_sendRawTransaction", JSONRPC: "2.0"}}
	start := time.Now()
	resp := bg.ExecuteMulticall(context.Background(), req, RPCRequestSourceHTTP)
	return resp, time.Since(start)
}

func requireAlreadyKnown(t *testing.T, resp *BackendGroupRPCResponse) {
	t.Helper()
	require.NoError(t, resp.error)
	require.Len(t, resp.RPCRes, 1)
	require.True(t, resp.RPCRes[0].IsError())
	require.Equal(t, "already known", resp.RPCRes[0].Error.Message)
}

func TestMulticallTimeoutReturnsRPCErrorWithoutWaitingForSlowBackend(t *testing.T) {
	servers := map[string]*multicallTestServer{
		"fast1": newMulticallTestServer(t, 0, http.StatusOK, multicallAlreadyKnown),
		"fast2": newMulticallTestServer(t, 0, http.StatusOK, multicallAlreadyKnown),
		"slow":  newMulticallTestServer(t, 3*time.Second, http.StatusOK, multicallTxAccepted),
	}
	bg := newMulticallTestGroup(200*time.Millisecond, servers, "fast1", "fast2", "slow")
	timeouts := backendGroupMulticallTimeoutsTotal.WithLabelValues(bg.Name)
	before := testutil.ToFloat64(timeouts)

	resp, elapsed := multicallSendTx(bg)

	requireAlreadyKnown(t, resp)
	require.Less(t, elapsed, time.Second)
	require.GreaterOrEqual(t, elapsed, 200*time.Millisecond)
	require.Contains(t, []string{"group/fast1", "group/fast2"}, resp.ServedBy)
	require.Equal(t, float64(1), testutil.ToFloat64(timeouts)-before)

	// the slow backend still receives the tx, and its late reply into the
	// buffered channel must neither block nor race with the returned call
	require.Equal(t, int32(1), servers["slow"].hits.Load())
	require.Eventually(t, func() bool { return servers["slow"].done.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
}

func TestMulticallTimeoutSuccessReturnsImmediately(t *testing.T) {
	servers := map[string]*multicallTestServer{
		"ok":   newMulticallTestServer(t, 0, http.StatusOK, multicallTxAccepted),
		"slow": newMulticallTestServer(t, 3*time.Second, http.StatusOK, multicallTxAccepted),
	}
	bg := newMulticallTestGroup(200*time.Millisecond, servers, "ok", "slow")

	resp, elapsed := multicallSendTx(bg)

	require.NoError(t, resp.error)
	require.False(t, resp.RPCRes[0].IsError())
	require.Equal(t, "group/ok", resp.ServedBy)
	require.Less(t, elapsed, 100*time.Millisecond)
}

func TestMulticallTimeoutWaitsForFirstRPCReplyAfterTimeout(t *testing.T) {
	servers := map[string]*multicallTestServer{
		"a": newMulticallTestServer(t, 400*time.Millisecond, http.StatusOK, multicallAlreadyKnown),
		"b": newMulticallTestServer(t, 400*time.Millisecond, http.StatusOK, multicallAlreadyKnown),
		"c": newMulticallTestServer(t, 2*time.Second, http.StatusOK, multicallAlreadyKnown),
	}
	bg := newMulticallTestGroup(100*time.Millisecond, servers, "a", "b", "c")
	timeouts := backendGroupMulticallTimeoutsTotal.WithLabelValues(bg.Name)
	before := testutil.ToFloat64(timeouts)

	resp, elapsed := multicallSendTx(bg)

	requireAlreadyKnown(t, resp)
	require.GreaterOrEqual(t, elapsed, 400*time.Millisecond)
	require.Less(t, elapsed, 1500*time.Millisecond, "must return the first reply, not wait for every backend")
	require.Equal(t, float64(1), testutil.ToFloat64(timeouts)-before)
}

func TestMulticallTimeoutTransportErrorDoesNotEndWait(t *testing.T) {
	servers := map[string]*multicallTestServer{
		"down": newMulticallTestServer(t, 0, http.StatusServiceUnavailable, `{"error":"down"}`),
		"slow": newMulticallTestServer(t, 400*time.Millisecond, http.StatusOK, multicallAlreadyKnown),
	}
	bg := newMulticallTestGroup(100*time.Millisecond, servers, "down", "slow")

	resp, elapsed := multicallSendTx(bg)

	requireAlreadyKnown(t, resp)
	require.Equal(t, "group/slow", resp.ServedBy)
	require.GreaterOrEqual(t, elapsed, 400*time.Millisecond)
}

func TestMulticallTimeoutNotRecordedForLastReply(t *testing.T) {
	servers := map[string]*multicallTestServer{
		"only": newMulticallTestServer(t, 300*time.Millisecond, http.StatusOK, multicallAlreadyKnown),
	}
	bg := newMulticallTestGroup(100*time.Millisecond, servers, "only")
	timeouts := backendGroupMulticallTimeoutsTotal.WithLabelValues(bg.Name)
	before := testutil.ToFloat64(timeouts)

	resp, _ := multicallSendTx(bg)

	requireAlreadyKnown(t, resp)
	require.Equal(t, before, testutil.ToFloat64(timeouts), "no replies were left to wait for")
}

func TestMulticallTimeoutNotRecordedForSuccessAfterTimer(t *testing.T) {
	servers := map[string]*multicallTestServer{
		"down": newMulticallTestServer(t, 0, http.StatusServiceUnavailable, `{"error":"down"}`),
		"slow": newMulticallTestServer(t, 300*time.Millisecond, http.StatusOK, multicallTxAccepted),
	}
	bg := newMulticallTestGroup(100*time.Millisecond, servers, "down", "slow")
	timeouts := backendGroupMulticallTimeoutsTotal.WithLabelValues(bg.Name)
	before := testutil.ToFloat64(timeouts)

	resp, elapsed := multicallSendTx(bg)

	require.NoError(t, resp.error)
	require.False(t, resp.RPCRes[0].IsError())
	require.Equal(t, "group/slow", resp.ServedBy)
	require.GreaterOrEqual(t, elapsed, 300*time.Millisecond)
	require.Equal(t, before, testutil.ToFloat64(timeouts), "the timer did not change the outcome")
}

func TestMulticallTimeoutAllTransportErrorsUnserviceable(t *testing.T) {
	servers := map[string]*multicallTestServer{
		"down1": newMulticallTestServer(t, 0, http.StatusServiceUnavailable, `{"error":"down"}`),
		"down2": newMulticallTestServer(t, 300*time.Millisecond, http.StatusServiceUnavailable, `{"error":"down"}`),
	}
	bg := newMulticallTestGroup(100*time.Millisecond, servers, "down1", "down2")

	before := getUnserviceableRequestCount(RPCRequestSourceHTTP)
	resp, _ := multicallSendTx(bg)
	after := getUnserviceableRequestCount(RPCRequestSourceHTTP)

	require.Error(t, resp.error)
	require.True(t, errors.Is(resp.error, ErrNoBackends))
	require.Equal(t, float64(1), after-before)
}

func TestMulticallTimeoutZeroKeepsWaitingForAllBackends(t *testing.T) {
	servers := map[string]*multicallTestServer{
		"fast1": newMulticallTestServer(t, 0, http.StatusOK, multicallAlreadyKnown),
		"fast2": newMulticallTestServer(t, 0, http.StatusOK, multicallAlreadyKnown),
		"slow":  newMulticallTestServer(t, 500*time.Millisecond, http.StatusOK, multicallAlreadyKnown),
	}
	bg := newMulticallTestGroup(0, servers, "fast1", "fast2", "slow")

	resp, elapsed := multicallSendTx(bg)

	requireAlreadyKnown(t, resp)
	require.GreaterOrEqual(t, elapsed, 500*time.Millisecond)
}

func TestMulticallSkipsUnhealthyBackends(t *testing.T) {
	servers := map[string]*multicallTestServer{
		"a":   newMulticallTestServer(t, 0, http.StatusOK, multicallAlreadyKnown),
		"b":   newMulticallTestServer(t, 0, http.StatusOK, multicallAlreadyKnown),
		"bad": newMulticallTestServer(t, 0, http.StatusOK, multicallAlreadyKnown),
	}
	bg := newMulticallTestGroup(0, servers, "a", "b", "bad")
	makeUnhealthy(bg.Backends[2])
	require.False(t, bg.Backends[2].IsHealthy())
	skipped := backendGroupMulticallSkippedTotal.WithLabelValues(bg.Name, "bad")
	before := testutil.ToFloat64(skipped)

	resp, _ := multicallSendTx(bg)

	requireAlreadyKnown(t, resp)
	require.Equal(t, int32(1), servers["a"].hits.Load())
	require.Equal(t, int32(1), servers["b"].hits.Load())
	require.Equal(t, int32(0), servers["bad"].hits.Load())
	require.Equal(t, float64(1), testutil.ToFloat64(skipped)-before)
}

func TestMulticallSendsToAllWhenNoneHealthy(t *testing.T) {
	servers := map[string]*multicallTestServer{
		"a": newMulticallTestServer(t, 0, http.StatusOK, multicallAlreadyKnown),
		"b": newMulticallTestServer(t, 0, http.StatusOK, multicallAlreadyKnown),
		"c": newMulticallTestServer(t, 0, http.StatusOK, multicallAlreadyKnown),
	}
	bg := newMulticallTestGroup(0, servers, "a", "b", "c")
	for _, be := range bg.Backends {
		makeUnhealthy(be)
	}
	skippedA := backendGroupMulticallSkippedTotal.WithLabelValues(bg.Name, "a")
	before := testutil.ToFloat64(skippedA)

	resp, _ := multicallSendTx(bg)

	requireAlreadyKnown(t, resp)
	for name, s := range servers {
		require.Equal(t, int32(1), s.hits.Load(), "backend %s", name)
	}
	require.Equal(t, before, testutil.ToFloat64(skippedA), "falling back to all backends is not a skip")
}

func TestMulticallTimeoutConfig(t *testing.T) {
	tests := []struct {
		name string
		line string
		want time.Duration
	}{
		{name: "unset disables", line: "", want: 0},
		{name: "zero disables", line: `multicall_timeout = "0s"`, want: 0},
		{name: "explicit value", line: `multicall_timeout = "500ms"`, want: 500 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfgToml := "[backend_groups.main]\nbackends = [\"a\"]\nrouting_strategy = \"multicall\"\n" + tt.line + "\n"
			var cfg Config
			_, err := toml.Decode(cfgToml, &cfg)
			require.NoError(t, err)
			require.Equal(t, tt.want, time.Duration(cfg.BackendGroups["main"].MulticallTimeout))
		})
	}
}

func TestStartRejectsNegativeMulticallTimeout(t *testing.T) {
	cfgToml := `
[backends.a]
rpc_url = "http://127.0.0.1:1"

[backend_groups.main]
backends = ["a"]
routing_strategy = "multicall"
multicall_timeout = "-1s"

[rpc_method_mappings]
eth_sendRawTransaction = "main"
`
	var cfg Config
	_, err := toml.Decode(cfgToml, &cfg)
	require.NoError(t, err)

	_, _, err = Start(&cfg)
	require.ErrorContains(t, err, "backend group main: multicall_timeout must be >= 0")
}
