package integration_tests

import (
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// TestAuthLabelMetricsEndToEnd checks that per-call, cache and WS notification
// metrics carry the [authentication] alias of the caller's key, over HTTP
// (including a cache hit) and WS (a mapped call, a relayed subscribe and its
// notification).
func TestAuthLabelMetricsEndToEnd(t *testing.T) {
	InitLogger()

	// Unique to this test: metrics are process-global.
	const (
		secret = "auth-label-e2e-secret"
		alias  = "auth-label-e2e"
	)

	redis, err := miniredis.Run()
	require.NoError(t, err)
	defer redis.Close()

	router := NewBatchRPCResponseRouter()
	// ProxydHTTPClient.SendRPC always sends id "999".
	router.SetRoute("eth_chainId", "999", "0x1")
	httpBackend := NewMockBackend(router)
	defer httpBackend.Close()

	// See rpc_calls_ws_test.go: this runs on the mock backend's goroutine, so it
	// must use t.Errorf, not require.
	wsBackend := NewMockWSBackend(nil, func(conn *websocket.Conn, msgType int, data []byte) {
		if !strings.Contains(string(data), "eth_subscribe") {
			return
		}
		for _, msg := range []string{
			`{"jsonrpc":"2.0","id":1,"result":"0xcafe"}`,
			`{"jsonrpc":"2.0","method":"eth_subscription","params":{"subscription":"0xcafe","result":{}}}`,
		} {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
				t.Errorf("writing %s: %v", msg, err)
				return
			}
		}
	}, nil)
	defer wsBackend.Close()

	config := ReadConfig("rpc_calls_cache")
	config.Server.RPCPort = 0
	config.Redis.URL = "redis://" + redis.Addr()
	config.Backends["good"].RPCURL = httpBackend.URL()
	config.Backends["good"].WSURL = wsBackend.URL()
	config.WSBackendGroup = "main"
	config.WSMethodWhitelist = []string{"eth_subscribe", "eth_chainId"}
	config.Authentication = map[string]string{secret: alias}

	url := startAuthAliasTestProxy(t, config)

	t.Run("http calls and cache", func(t *testing.T) {
		client := NewProxydClient(url + "/" + secret)
		cacheLabels := map[string]string{"auth": alias, "method": "eth_chainId"}
		callLabels := func(backend string) map[string]string {
			return map[string]string{
				"auth":         alias,
				"backend_name": backend,
				"method_name":  "eth_chainId",
				"status_code":  "200",
				"transport":    "http",
			}
		}
		beforeMisses := sumCounter(t, "proxyd_cache_misses_total", cacheLabels)
		beforeHits := sumCounter(t, "proxyd_cache_hits_total", cacheLabels)
		beforeBackend := sumRPCCalls(t, callLabels("good"))
		beforeCache := sumRPCCalls(t, callLabels("cache"))

		// The first call misses the cache and is served by the backend; the
		// second is served from the cache.
		for range 2 {
			_, code, err := client.SendRPC("eth_chainId", nil)
			require.NoError(t, err)
			require.Equal(t, 200, code)
		}

		require.Equal(t, beforeMisses+1, sumCounter(t, "proxyd_cache_misses_total", cacheLabels))
		require.Equal(t, beforeHits+1, sumCounter(t, "proxyd_cache_hits_total", cacheLabels))
		require.Equal(t, beforeBackend+1, sumRPCCalls(t, callLabels("good")))
		require.Equal(t, beforeCache+1, sumRPCCalls(t, callLabels("cache")))
	})

	t.Run("ws calls and notifications", func(t *testing.T) {
		mappedLabels := map[string]string{"auth": alias, "method_name": "eth_chainId", "transport": "ws"}
		relayedLabels := map[string]string{"auth": alias, "method_name": "eth_subscribe", "status_code": "relayed", "transport": "ws"}
		notifLabels := map[string]string{"auth": alias}
		beforeMapped := sumRPCCalls(t, mappedLabels)
		beforeRelayed := sumRPCCalls(t, relayedLabels)
		beforeNotifs := sumCounter(t, "proxyd_rpc_notifications_total", notifLabels)

		received := make(chan struct{}, 8)
		client, err := NewProxydWSClient(strings.Replace(url, "http://", "ws://", 1)+"/"+secret, func(int, []byte) {
			received <- struct{}{}
		}, nil)
		require.NoError(t, err)
		defer client.HardClose()

		wait := func(n int) {
			t.Helper()
			for i := range n {
				select {
				case <-received:
				case <-time.After(10 * time.Second):
					t.Fatalf("timed out waiting for WS message %d", i)
				}
			}
		}

		require.NoError(t, client.WriteMessage(websocket.TextMessage,
			[]byte(`{"jsonrpc":"2.0","id":999,"method":"eth_chainId","params":[]}`)))
		wait(1)
		require.NoError(t, client.WriteMessage(websocket.TextMessage,
			[]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_subscribe","params":["newHeads"]}`)))
		wait(2) // the subscribe response and one notification

		// The counters are incremented after the client write, so allow for the
		// client seeing the message first.
		require.Eventually(t, func() bool {
			return sumRPCCalls(t, mappedLabels) == beforeMapped+1 &&
				sumRPCCalls(t, relayedLabels) == beforeRelayed+1 &&
				sumCounter(t, "proxyd_rpc_notifications_total", notifLabels) == beforeNotifs+1
		}, 5*time.Second, 20*time.Millisecond)
	})
}
