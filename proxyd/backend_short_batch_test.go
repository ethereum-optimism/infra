package proxyd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

func shortBatchTestReqs() []*RPCReq {
	return []*RPCReq{
		{JSONRPC: "2.0", Method: "eth_chainId", ID: json.RawMessage(`1`)},
		{JSONRPC: "2.0", Method: "eth_chainId", ID: json.RawMessage(`2`)},
		{JSONRPC: "2.0", Method: "eth_chainId", ID: json.RawMessage(`3`)},
	}
}

var shortBatchReplies = []struct {
	name string
	body string
	err  error
}{
	{"short array", `[{"jsonrpc":"2.0","id":1,"result":"0x1"},{"jsonrpc":"2.0","id":2,"result":"0x1"}]`, ErrBackendUnexpectedJSONRPC},
	{"single parse error object", `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}`, ErrBackendUnexpectedJSONRPC},
	{"null body", `null`, ErrBackendUnexpectedJSONRPC},
}

// A reply that is not JSON at all is a backend fault and still counts against its health.
func TestUnparseableBatchReplyCountedAsBackendError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html>bad gateway</html>`))
	}))
	defer server.Close()

	be := NewBackend("be", server.URL, "", semaphore.NewWeighted(100), WithMaxRetries(0))
	for i := 0; i < 20; i++ {
		_, err := be.Forward(context.Background(), shortBatchTestReqs(), true)
		require.ErrorIs(t, err, ErrBackendBadResponse)
	}
	require.Equal(t, float64(20), be.intermittentErrorsSlidingWindow.Sum())
	require.False(t, be.IsHealthy())
}

// Replies shaped by the client's batch must not count against the backend's health.
func TestShortBatchReplyNotCountedAsBackendError(t *testing.T) {
	for _, tt := range shortBatchReplies {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			be := NewBackend("be", server.URL, "", semaphore.NewWeighted(100), WithMaxRetries(0))
			for i := 0; i < 20; i++ {
				_, err := be.Forward(context.Background(), shortBatchTestReqs(), true)
				require.ErrorIs(t, err, tt.err)
			}
			require.GreaterOrEqual(t, be.networkRequestsSlidingWindow.Sum(), float64(10))
			require.Zero(t, be.intermittentErrorsSlidingWindow.Sum())
			require.Zero(t, be.ErrorRate())
			require.True(t, be.IsHealthy())
		})
	}
}

func newShortBatchTestGroup(t *testing.T, firstBody, secondBody string) (*BackendGroup, *atomic.Int32, *atomic.Int32) {
	var firstCalls, secondCalls atomic.Int32
	newServer := func(calls *atomic.Int32, body string) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(server.Close)
		return server
	}
	first, second := newServer(&firstCalls, firstBody), newServer(&secondCalls, secondBody)
	bg := &BackendGroup{
		Name: "bg",
		Backends: []*Backend{
			NewBackend("first", first.URL, "", semaphore.NewWeighted(100), WithMaxRetries(0)),
			NewBackend("second", second.URL, "", semaphore.NewWeighted(100), WithMaxRetries(0)),
		},
	}
	return bg, &firstCalls, &secondCalls
}

const completeBatchReply = `[{"jsonrpc":"2.0","id":1,"result":"0x1"},{"jsonrpc":"2.0","id":2,"result":"0x1"},{"jsonrpc":"2.0","id":3,"result":"0x1"}]`

// A batch one backend answered incompletely fails over to the next backend, and the
// incomplete reply does not count against the first backend's health.
func TestIncompleteBatchReplyFailsOver(t *testing.T) {
	for _, tt := range shortBatchReplies {
		t.Run(tt.name, func(t *testing.T) {
			bg, firstCalls, secondCalls := newShortBatchTestGroup(t, tt.body, completeBatchReply)
			res := bg.ForwardRequestToBackendGroup(shortBatchTestReqs(), bg.Backends, context.Background(), true, RPCRequestSourceHTTP)
			require.NoError(t, res.error)
			require.Len(t, res.RPCRes, 3)
			require.Equal(t, "bg/second", res.ServedBy)
			require.Equal(t, int32(1), firstCalls.Load())
			require.Equal(t, int32(1), secondCalls.Load())
			require.Zero(t, bg.Backends[0].intermittentErrorsSlidingWindow.Sum())
		})
	}
}

// When every backend answers incompletely the request fails without counting against
// any backend's health.
func TestIncompleteBatchReplyOnAllBackends(t *testing.T) {
	for _, tt := range shortBatchReplies {
		t.Run(tt.name, func(t *testing.T) {
			bg, firstCalls, secondCalls := newShortBatchTestGroup(t, tt.body, tt.body)
			res := bg.ForwardRequestToBackendGroup(shortBatchTestReqs(), bg.Backends, context.Background(), true, RPCRequestSourceHTTP)
			require.ErrorIs(t, res.error, ErrNoBackends)
			require.Equal(t, int32(1), firstCalls.Load())
			require.Equal(t, int32(1), secondCalls.Load())
			for _, be := range bg.Backends {
				require.Zero(t, be.intermittentErrorsSlidingWindow.Sum(), be.Name)
			}
		})
	}
}

// A batch reply with more elements than were sent is a backend fault and counts against
// its health.
func TestOversizedBatchReplyCountedAsBackendError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"jsonrpc":"2.0","id":1,"result":"0x1"},{"jsonrpc":"2.0","id":2,"result":"0x1"},{"jsonrpc":"2.0","id":3,"result":"0x1"},{"jsonrpc":"2.0","id":4,"result":"0x1"}]`))
	}))
	defer server.Close()

	be := NewBackend("be", server.URL, "", semaphore.NewWeighted(100), WithMaxRetries(0))
	for i := 0; i < 20; i++ {
		_, err := be.Forward(context.Background(), shortBatchTestReqs(), true)
		require.ErrorIs(t, err, ErrBackendUnexpectedJSONRPC)
	}
	require.Equal(t, float64(20), be.intermittentErrorsSlidingWindow.Sum())
	require.False(t, be.IsHealthy())
}
