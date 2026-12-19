package proxyd

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

func TestAuthLabel(t *testing.T) {
	// The deferred duration recorder in HandleRPC passes a nil ctx when
	// populateContext rejected the request.
	var nilCtx context.Context
	require.Equal(t, "none", authLabel(nilCtx))
	require.Equal(t, "none", authLabel(context.Background()))

	ctx := context.WithValue(context.Background(), ContextKeyAuth, "alpha") // nolint:staticcheck
	require.Equal(t, "alpha", authLabel(ctx))
}

// echoIDBackend answers eth_chainId for single and batch requests, echoing each id.
func echoIDBackend(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		type res struct {
			JSONRPC string          `json:"jsonrpc"`
			Result  string          `json:"result"`
			ID      json.RawMessage `json:"id"`
		}
		var reqs []RPCReq
		if IsBatch(body) {
			if err := json.Unmarshal(body, &reqs); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			out := make([]res, len(reqs))
			for i, req := range reqs {
				out[i] = res{JSONRPC: "2.0", Result: "0x1", ID: req.ID}
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		var req RPCReq
		if err := json.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(res{JSONRPC: "2.0", Result: "0x1", ID: req.ID})
	}))
}

func TestRequestMetricsCarryAuthAlias(t *testing.T) {
	// Unique to this test: metrics are process-global and other tests also use
	// authenticated servers.
	const (
		secret = "auth-label-test-secret"
		alias  = "auth-label-test-alias"
	)

	backend := echoIDBackend(t)
	defer backend.Close()

	group := &BackendGroup{
		Name:     "main",
		Backends: []*Backend{NewBackend("reth-0", backend.URL, "", semaphore.NewWeighted(1))},
	}
	srv := newMethodDurationServer(t, map[string]string{"eth_chainId": "main"}, map[string]*BackendGroup{"main": group}, 1024)
	srv.authenticatedPaths = map[string]string{secret: alias}

	send := func(key, body string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/"+key, strings.NewReader(body))
		req = mux.SetURLVars(req, map[string]string{"authorization": key})
		rec := httptest.NewRecorder()
		srv.HandleRPC(rec, req)
		return rec.Code
	}
	calls := func(auth string) float64 {
		t.Helper()
		return gatherCounter(t, "proxyd_rpc_calls_total", map[string]string{
			"auth":         auth,
			"backend_name": "reth-0",
			"method_name":  "eth_chainId",
			"status_code":  "200",
			"transport":    "http",
		})
	}
	durations := func(auth, method string) uint64 {
		t.Helper()
		return gatherHistogramSampleCount(t, "proxyd_http_request_by_method_duration_seconds",
			map[string]string{"auth": auth, "method_name": method})
	}
	codes := func(auth, code string) float64 {
		t.Helper()
		return gatherCounter(t, "proxyd_http_response_codes_total",
			map[string]string{"auth": auth, "status_code": code})
	}

	t.Run("single call is labelled with the alias", func(t *testing.T) {
		beforeCalls, beforeDur, beforeCodes := calls(alias), durations(alias, "eth_chainId"), codes(alias, "200")
		require.Equal(t, http.StatusOK, send(secret, `{"jsonrpc":"2.0","method":"eth_chainId","params":[],"id":1}`))
		require.Equal(t, beforeCalls+1, calls(alias))
		require.Equal(t, beforeDur+1, durations(alias, "eth_chainId"))
		require.Equal(t, beforeCodes+1, codes(alias, "200"))
	})

	t.Run("batch elements are labelled with the alias", func(t *testing.T) {
		beforeCalls, beforeDur := calls(alias), durations(alias, MethodBatch)
		require.Equal(t, http.StatusOK, send(secret,
			`[{"jsonrpc":"2.0","method":"eth_chainId","params":[],"id":1},{"jsonrpc":"2.0","method":"eth_chainId","params":[],"id":2}]`))
		require.Equal(t, beforeCalls+2, calls(alias))
		require.Equal(t, beforeDur+1, durations(alias, MethodBatch))
	})

	t.Run("invalid key is labelled none", func(t *testing.T) {
		beforeCodes, beforeDur := codes("none", "401"), durations("none", MethodUnknown)
		require.Equal(t, http.StatusUnauthorized, send("not-a-configured-key", `{"jsonrpc":"2.0","method":"eth_chainId","params":[],"id":1}`))
		require.Equal(t, beforeCodes+1, codes("none", "401"))
		require.Equal(t, beforeDur+1, durations("none", MethodUnknown))
	})

	t.Run("the key never appears as a label value", func(t *testing.T) {
		mfs, err := prometheus.DefaultGatherer.Gather()
		require.NoError(t, err)
		for _, mf := range mfs {
			for _, m := range mf.GetMetric() {
				for _, l := range m.GetLabel() {
					require.NotEqual(t, secret, l.GetValue(), "%s{%s} exposes the API key", mf.GetName(), l.GetName())
				}
			}
		}
	})
}

func TestRPCCacheMetricsCarryAuthAlias(t *testing.T) {
	const alias = "auth-label-cache-alias"
	ctx := context.WithValue(context.Background(), ContextKeyAuth, alias) // nolint:staticcheck
	cache := newRPCCache(newMemoryCache(0, 0, 0))
	req := &RPCReq{JSONRPC: "2.0", Method: "eth_chainId", ID: []byte("1")}
	labels := map[string]string{"auth": alias, "method": "eth_chainId"}

	beforeMiss := gatherCounter(t, "proxyd_cache_misses_total", labels)
	res, err := cache.GetRPC(ctx, req)
	require.NoError(t, err)
	require.Nil(t, res)
	require.Equal(t, beforeMiss+1, gatherCounter(t, "proxyd_cache_misses_total", labels))

	require.NoError(t, cache.PutRPC(ctx, req, &RPCRes{JSONRPC: "2.0", Result: "0xff", ID: req.ID}))

	beforeHit := gatherCounter(t, "proxyd_cache_hits_total", labels)
	res, err = cache.GetRPC(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, beforeHit+1, gatherCounter(t, "proxyd_cache_hits_total", labels))
}
