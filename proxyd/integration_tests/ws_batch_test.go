package integration_tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum-optimism/infra/proxyd"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

const (
	wsBatchRejected   = `{"jsonrpc":"2.0","error":{"code":-32600,"message":"batch rejected: another request in the batch was rejected"},"id":%d}`
	wsBatchOverLimit  = `{"jsonrpc":"2.0","error":{"code":-32016,"message":"over rate limit with special message"},"id":%d}`
	wsBatchNotAllowed = `{"jsonrpc":"2.0","error":{"code":-32601,"message":"rpc method is not whitelisted"},"id":%d}`
	wsBatchNotRelayed = `{"jsonrpc":"2.0","error":{"code":-32600,"message":"method cannot be batched over websocket"},"id":%d}`
	wsResult          = `{"jsonrpc":"2.0","id":%d,"result":"0x1"}`
	wsBackendError    = `{"jsonrpc":"2.0","id":%d,"error":{"code":-32000,"message":"boom"}}`
)

// wsBatchBackend answers a batch with one result per request (an error for
// eth_getBalance), and records the frames it received.
type wsBatchBackend struct {
	mu     sync.Mutex
	frames []string
}

func (b *wsBatchBackend) onMessage(conn *websocket.Conn, msgType int, data []byte) {
	b.mu.Lock()
	b.frames = append(b.frames, string(data))
	b.mu.Unlock()

	var reqs []struct {
		ID     int    `json:"id"`
		Method string `json:"method"`
	}
	if err := json.Unmarshal(data, &reqs); err != nil {
		var req struct {
			ID int `json:"id"`
		}
		_ = json.Unmarshal(data, &req)
		_ = conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(wsResult, req.ID)))
		return
	}
	res := make([]string, len(reqs))
	for i, r := range reqs {
		if r.Method == "eth_getBalance" {
			res[i] = fmt.Sprintf(wsBackendError, r.ID)
		} else {
			res[i] = fmt.Sprintf(wsResult, r.ID)
		}
	}
	_ = conn.WriteMessage(websocket.TextMessage, []byte("["+strings.Join(res, ",")+"]"))
}

func (b *wsBatchBackend) received() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.frames...)
}

func startWSBatchProxyd(t *testing.T, enabled bool) (*wsBatchBackend, func()) {
	backend := new(wsBatchBackend)
	mock := NewMockWSBackend(nil, backend.onMessage, nil)
	require.NoError(t, os.Setenv("GOOD_BACKEND_RPC_URL", mock.URL()))

	config := ReadConfig("ws_batch")
	config.Server.EnableWSBatches = enabled
	_, shutdown, err := proxyd.Start(config)
	require.NoError(t, err)
	return backend, func() {
		shutdown()
		mock.Close()
	}
}

// wsRoundTrip sends each frame from the given client IP on one connection and
// returns the replies in order.
func wsRoundTrip(t *testing.T, ip string, frames ...string) []string {
	h := make(http.Header)
	h.Set("X-Forwarded-For", ip)
	resCh := make(chan string, len(frames))
	client, err := NewProxydWSClientWithHeaders("ws://127.0.0.1:8546", h, func(msgType int, data []byte) {
		resCh <- string(data)
	}, nil)
	require.NoError(t, err)
	defer client.HardClose()

	res := make([]string, 0, len(frames))
	for _, f := range frames {
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(f)))
		select {
		case r := <-resCh:
			res = append(res, r)
		case <-time.After(5 * time.Second):
			t.Fatalf("no reply to %s", f)
		}
	}
	return res
}

func wsReq(id int, method string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":[]}`, id, method)
}

func wsBatch(reqs ...string) string {
	return "[" + strings.Join(reqs, ",") + "]"
}

func TestWSBatchDisabled(t *testing.T) {
	backend, stop := startWSBatchProxyd(t, false)
	defer stop()

	res := wsRoundTrip(t, "1.1.1.1", wsBatch(wsReq(1, "eth_blockNumber")))
	require.JSONEq(t, `{"jsonrpc":"2.0","error":{"code":-32700,"message":"parse error"},"id":null}`, res[0])
	require.Empty(t, backend.received())
}

func TestWSBatch(t *testing.T) {
	backend, stop := startWSBatchProxyd(t, true)
	defer stop()

	t.Run("relayed as-is", func(t *testing.T) {
		batch := wsBatch(wsReq(1, "eth_blockNumber"), wsReq(2, "eth_subscribe"))
		res := wsRoundTrip(t, "2.2.2.1", batch)
		require.JSONEq(t, wsBatch(fmt.Sprintf(wsResult, 1), fmt.Sprintf(wsResult, 2)), res[0])
		frames := backend.received()
		require.Equal(t, batch, frames[len(frames)-1])
	})

	t.Run("empty batch", func(t *testing.T) {
		res := wsRoundTrip(t, "2.2.2.2", "[]")
		require.JSONEq(t, `{"jsonrpc":"2.0","error":{"code":-32600,"message":"must specify at least one batch call"},"id":null}`, res[0])
	})

	t.Run("over max size", func(t *testing.T) {
		before := len(backend.received())
		res := wsRoundTrip(t, "2.2.2.3", wsBatch(wsReq(1, "eth_blockNumber"), wsReq(2, "eth_blockNumber"), wsReq(3, "eth_blockNumber"), wsReq(4, "eth_blockNumber")))
		require.JSONEq(t, `{"jsonrpc":"2.0","error":{"code":-32014,"message":"too many RPC calls in batch request"},"id":null}`, res[0])
		require.Len(t, backend.received(), before)
	})

	t.Run("mapped method rejects the batch", func(t *testing.T) {
		before := len(backend.received())
		res := wsRoundTrip(t, "2.2.2.4", wsBatch(wsReq(1, "eth_blockNumber"), wsReq(2, "eth_chainId")))
		require.JSONEq(t, wsBatch(fmt.Sprintf(wsBatchRejected, 1), fmt.Sprintf(wsBatchNotRelayed, 2)), res[0])
		require.Len(t, backend.received(), before)
	})

	t.Run("eth_accounts rejects the batch", func(t *testing.T) {
		before := len(backend.received())
		res := wsRoundTrip(t, "2.2.2.7", wsBatch(wsReq(1, "eth_blockNumber"), wsReq(2, "eth_accounts")))
		require.JSONEq(t, wsBatch(fmt.Sprintf(wsBatchRejected, 1), fmt.Sprintf(wsBatchNotRelayed, 2)), res[0])
		require.Len(t, backend.received(), before)
	})

	t.Run("backend errors in a batch reply are recorded", func(t *testing.T) {
		labels := map[string]string{"backend_name": "good", "error_code": "-32000"}
		before := sumCounter(t, "proxyd_rpc_errors_total", labels)
		res := wsRoundTrip(t, "2.2.2.8", wsBatch(wsReq(1, "eth_getBalance"), wsReq(2, "eth_getBalance"), wsReq(3, "eth_blockNumber")))
		require.JSONEq(t, wsBatch(fmt.Sprintf(wsBackendError, 1), fmt.Sprintf(wsBackendError, 2), fmt.Sprintf(wsResult, 3)), res[0])
		require.Equal(t, before+2, sumCounter(t, "proxyd_rpc_errors_total", labels))
	})

	t.Run("invalid element rejects the batch without using quota", func(t *testing.T) {
		before := len(backend.received())
		res := wsRoundTrip(t, "2.2.2.5",
			wsBatch(wsReq(1, "eth_blockNumber"), wsReq(2, "eth_whatever"), `{"id":3}`),
			wsBatch(wsReq(4, "eth_blockNumber"), wsReq(5, "eth_blockNumber"), wsReq(6, "eth_blockNumber")),
			wsReq(7, "eth_blockNumber"),
			wsReq(8, "eth_blockNumber"),
		)
		require.JSONEq(t, wsBatch(fmt.Sprintf(wsBatchRejected, 1), fmt.Sprintf(wsBatchNotAllowed, 2),
			`{"jsonrpc":"2.0","error":{"code":-32600,"message":"invalid JSON-RPC version"},"id":null}`), res[0])
		require.JSONEq(t, wsBatch(fmt.Sprintf(wsResult, 4), fmt.Sprintf(wsResult, 5), fmt.Sprintf(wsResult, 6)), res[1])
		require.JSONEq(t, fmt.Sprintf(wsResult, 7), res[2])
		require.JSONEq(t, fmt.Sprintf(wsBatchOverLimit, 8), res[3])
		require.Len(t, backend.received(), before+2)
	})

	t.Run("batches rejected as a whole use no quota", func(t *testing.T) {
		before := len(backend.received())
		four := make([]string, 4)
		for i := range four {
			four[i] = wsReq(i+1, "eth_blockNumber")
		}
		res := wsRoundTrip(t, "2.2.2.9", "[{", "[]", wsBatch(four...), wsBatch(four[:3]...), wsReq(10, "eth_blockNumber"), wsReq(11, "eth_blockNumber"))
		require.JSONEq(t, `{"jsonrpc":"2.0","error":{"code":-32700,"message":"parse error"},"id":null}`, res[0])
		require.Contains(t, res[1], "must specify at least one batch call")
		require.Contains(t, res[2], "too many RPC calls in batch request")
		require.JSONEq(t, wsBatch(fmt.Sprintf(wsResult, 1), fmt.Sprintf(wsResult, 2), fmt.Sprintf(wsResult, 3)), res[3])
		require.JSONEq(t, fmt.Sprintf(wsResult, 10), res[4])
		require.JSONEq(t, fmt.Sprintf(wsBatchOverLimit, 11), res[5])
		require.Len(t, backend.received(), before+2)
	})

	t.Run("every element counts toward the rate limit", func(t *testing.T) {
		before := len(backend.received())
		res := wsRoundTrip(t, "2.2.2.6",
			wsBatch(wsReq(1, "eth_blockNumber"), wsReq(2, "eth_blockNumber"), wsReq(3, "eth_blockNumber")),
			wsBatch(wsReq(4, "eth_blockNumber"), wsReq(5, "eth_blockNumber")),
		)
		require.JSONEq(t, wsBatch(fmt.Sprintf(wsResult, 1), fmt.Sprintf(wsResult, 2), fmt.Sprintf(wsResult, 3)), res[0])
		require.JSONEq(t, wsBatch(fmt.Sprintf(wsBatchRejected, 4), fmt.Sprintf(wsBatchOverLimit, 5)), res[1])
		require.Len(t, backend.received(), before+1)
	})
}
