package proxyd

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

func TestStripXFF(t *testing.T) {
	tests := []struct {
		in, out string
	}{
		{"1.2.3, 4.5.6, 7.8.9", "1.2.3"},
		{"1.2.3,4.5.6", "1.2.3"},
		{" 1.2.3 , 4.5.6 ", "1.2.3"},
	}

	for _, test := range tests {
		actual := stripXFF(test.in)
		assert.Equal(t, test.out, actual)
	}
}

func TestLimitedHTTPClientDoLimited(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	t.Run("unlimited requests", func(t *testing.T) {
		client := &LimitedHTTPClient{
			Client:      http.Client{},
			sem:         nil,
			backendName: "test-unlimited",
		}

		req, err := http.NewRequest("GET", server.URL, nil)
		require.NoError(t, err)

		resp, err := client.DoLimited(req, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		resp.Body.Close()
	})

	t.Run("limited requests", func(t *testing.T) {
		sem := semaphore.NewWeighted(1)
		client := &LimitedHTTPClient{
			Client:      http.Client{},
			sem:         sem,
			backendName: "test-limited",
		}

		req, err := http.NewRequest("GET", server.URL, nil)
		require.NoError(t, err)

		resp, err := client.DoLimited(req, nil)
		if resp != nil {
			defer resp.Body.Close()
		}
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)

		// Exhaust semaphore
		require.True(t, sem.TryAcquire(1))

		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		req, err = http.NewRequestWithContext(ctx, "GET", server.URL, nil)
		require.NoError(t, err)

		resp, err = client.DoLimited(req, nil)
		if resp != nil {
			defer resp.Body.Close()
		}
		require.Error(t, err)
		require.Contains(t, err.Error(), "too many requests")
		require.ErrorIs(t, err, ErrTooManyRequests)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Nil(t, resp)
	})
}

// A deadline that expires while queued for the shared RPC semaphore never
// reaches the backend, so it must not count toward the backend's error rate.
func TestSemaphoreTimeoutNotCountedAsBackendError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
	}))
	defer server.Close()

	sem := semaphore.NewWeighted(1)
	require.True(t, sem.TryAcquire(1)) // queue is full
	be := NewBackend("be", server.URL, "", sem, WithMaxRetries(0))

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := be.doForward(ctx, []*RPCReq{{ID: []byte("1"), Method: "eth_chainId"}}, false)

	require.ErrorIs(t, err, ErrTooManyRequests)
	require.Zero(t, be.intermittentErrorsSlidingWindow.Sum())
}

func TestWSProxierRequestSlotLimit(t *testing.T) {
	w := &WSProxier{requestSem: semaphore.NewWeighted(1)}

	require.True(t, w.acquireRequestSlot())
	require.False(t, w.acquireRequestSlot())

	w.releaseRequestSlot()
	require.True(t, w.acquireRequestSlot())
	w.releaseRequestSlot()
}

func TestBackendProxyWSReleasesSlotOnDialFailure(t *testing.T) {
	b := &Backend{
		Name:   "bad-ws",
		wsURL:  "://invalid",
		dialer: websocket.DefaultDialer,
		wsSem:  semaphore.NewWeighted(1),
	}

	_, err := b.ProxyWS(nil, NewStringSetFromStrings([]string{"eth_subscribe"}), 0)
	require.Error(t, err)
	require.True(t, b.wsSem.TryAcquire(1))
	b.wsSem.Release(1)
}

func TestShouldHandleWSRPCTxValidationOnlyMethod(t *testing.T) {
	srv := &Server{
		enableTxValidation:  true,
		txValidationMethods: NewTxValidationMethodSet([]string{"eth_call"}),
	}

	require.True(t, srv.shouldHandleWSRPC(&RPCReq{Method: "eth_call"}))
}

func TestClientDisconnectionFlow499(t *testing.T) {
	initialCount := getHttpResponseCodeCount("499")

	backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			// Context cancelled - return immediately to simulate backend detecting cancellation
			return
		case <-time.After(100 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","result":"0x1","id":1}`))
		}
	}))
	defer backendServer.Close()

	backend := NewBackend("test-backend", backendServer.URL, "", semaphore.NewWeighted(1))
	require.Equal(t, []int{400, 413}, backend.allowedStatusCodes) // default allowed status codes
	backendGroup := &BackendGroup{
		Name:     "test-group",
		Backends: []*Backend{backend},
	}

	rpcMethodMappings := map[string]string{
		"eth_blockNumber": "test-group",
	}

	proxydServer, err := NewServer(
		map[string]*BackendGroup{"test-group": backendGroup},
		backendGroup,
		NewStringSetFromStrings([]string{"eth_blockNumber"}),
		rpcMethodMappings,
		1024*1024,               // maxBodySize
		map[string]string{},     // authenticatedPaths
		false,                   // publicAccess
		5*time.Second,           // timeout - longer than our test
		10,                      // maxUpstreamBatchSize
		false,                   // enableServedByHeader
		&NoopRPCCache{},         // cache
		RateLimitConfig{},       // rateLimitConfig
		SenderRateLimitConfig{}, // senderRateLimitConfig
		SenderRateLimitConfig{}, // interopSenderRateLimitConfig
		false,                   // enableRequestLog
		0,                       // maxRequestBodyLogLen
		0,                       // requestLogSampleRate
		100,                     // maxBatchSize
		func(dur time.Duration, max int, prefix string) FrontendRateLimiter {
			return NoopFrontendRateLimiter
		}, // limiterFactory
		InteropValidationConfig{},          // interopValidatingConfig
		NewFirstFilterStrategy([]string{}), // interopStrategy
		false,                              // enableTxHashLogging
		nil,                                // limExemptKeys
		TxValidationMiddlewareConfig{},     // txValidationConfig
		10*time.Second,                     // gracefulShutdownDuration
		defaultMaxConcurrentWSRPCs,         // maxConcurrentWSRPCs
	)
	require.NoError(t, err)

	reqBody := `{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":1}`

	httpReq := httptest.NewRequest("POST", "/", strings.NewReader(reqBody))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Forwarded-For", "127.0.0.1")

	ctx, cancel := context.WithCancel(httpReq.Context())
	httpReq = httpReq.WithContext(ctx)

	rr := httptest.NewRecorder()

	// Start the request in a goroutine and cancel it immediately to simulate client disconnection
	done := make(chan bool)
	go func() {
		defer func() { done <- true }()
		proxydServer.HandleRPC(rr, httpReq)
	}()

	cancel()
	<-done

	t.Logf("Response status code: %d", rr.Code)

	finalCount := getHttpResponseCodeCount("499")

	assert.Greater(t, finalCount, initialCount, "httpResponseCodesTotal should be incremented for 499 status code")
}

func TestAllowedStatusCodes(t *testing.T) {
	unhealthyBackendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","error":{"code":-32000,"message":"backend has a foo problem"},"id":1}`))
	}))
	defer unhealthyBackendServer.Close()

	healthyBackendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","result":"0x1","id":1}`))
	}))
	defer healthyBackendServer.Close()

	unhealthyBackend := NewBackend("test-backend-healthy", unhealthyBackendServer.URL, "", semaphore.NewWeighted(1))
	healthyBackend := NewBackend("test-backend-unhealthy", healthyBackendServer.URL, "", semaphore.NewWeighted(1))

	require.Equal(t, []int{400, 413}, healthyBackend.allowedStatusCodes) // default allowed status codes

	healthyBackend.allowedStatusCodes = []int{} // no need to explicitly allow 200
	res, err := healthyBackend.doForward(context.Background(), []*RPCReq{{ID: []byte("1"), Method: "eth_blockNumber"}}, false)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Nil(t, res[0].Error) // denoting a successful RPC response

	res, err = unhealthyBackend.doForward(context.Background(), []*RPCReq{{ID: []byte("1"), Method: "eth_blockNumber"}}, false)
	require.Error(t, err)
	require.Nil(t, res)
	require.ErrorContains(t, err, "response code 503")

	unhealthyBackend.allowedStatusCodes = []int{503}
	res, err = unhealthyBackend.doForward(context.Background(), []*RPCReq{{ID: []byte("1"), Method: "eth_blockNumber"}}, false)
	require.NoError(t, err)
	require.NotNil(t, res)
	// denotes the RPC response holding the error
	require.NotNil(t, res[0].Error)
	require.Equal(t, -32000, res[0].Error.Code)
	require.Equal(t, "backend has a foo problem", res[0].Error.Message)
	require.Equal(t, http.StatusServiceUnavailable, res[0].Error.HTTPErrorCode)
}

func getHttpResponseCodeCount(statusCode string) float64 {
	metricFamilies, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		return 0
	}

	for _, mf := range metricFamilies {
		if mf.GetName() == "proxyd_http_response_codes_total" {
			for _, metric := range mf.GetMetric() {
				for _, label := range metric.GetLabel() {
					if label.GetName() == "status_code" && label.GetValue() == statusCode {
						return metric.GetCounter().GetValue()
					}
				}
			}
		}
	}
	return 0
}

func TestWithDialTimeout(t *testing.T) {
	t.Run("clones the default transport when none is set", func(t *testing.T) {
		be := NewBackend("be", "http://127.0.0.1:1", "", nil, WithDialTimeout(250*time.Millisecond))
		tr, ok := be.client.Transport.(*http.Transport)
		require.True(t, ok)
		require.NotSame(t, http.DefaultTransport, tr, "must not mutate the shared default transport")
		require.NotNil(t, tr.DialContext)
		require.NotNil(t, tr.Proxy, "default transport settings should be preserved")
	})

	t.Run("keeps an existing TLS config", func(t *testing.T) {
		tlsCfg := &tls.Config{ServerName: "example.internal"}
		be := NewBackend("be", "https://127.0.0.1:1", "", nil, WithTLSConfig(tlsCfg), WithDialTimeout(250*time.Millisecond))
		tr, ok := be.client.Transport.(*http.Transport)
		require.True(t, ok)
		require.Same(t, tlsCfg, tr.TLSClientConfig)
		require.NotNil(t, tr.DialContext)
	})

	t.Run("zero leaves the transport untouched", func(t *testing.T) {
		be := NewBackend("be", "http://127.0.0.1:1", "", nil, WithDialTimeout(0))
		require.Nil(t, be.client.Transport)
	})
}

// Latency recorded by doForward excludes time queued for a concurrency-limiter slot.
func TestDoForwardLatencyExcludesSemaphoreWait(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","result":"0x1","id":1}`))
	}))
	defer server.Close()

	sem := semaphore.NewWeighted(1)
	require.True(t, sem.TryAcquire(1)) // hold the only slot

	backend := NewBackend("test-backend", server.URL, "", sem)

	releasedAt := make(chan time.Time, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		releasedAt <- time.Now()
		sem.Release(1)
	}()

	_, err := backend.doForward(context.Background(), []*RPCReq{{ID: []byte("1"), Method: "eth_blockNumber"}}, false)
	require.NoError(t, err)
	sinceRelease := time.Since(<-releasedAt)

	// The timer starts after the slot is acquired, which is after the release.
	latency := time.Duration(backend.latencySlidingWindow.Avg())
	require.Positive(t, latency)
	require.LessOrEqual(t, latency, sinceRelease)
}

// Poller requests and client requests do not share concurrency slots.
func TestPollerAndClientSemaphoresAreIndependent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","result":"0x1","id":1}`))
	}))
	defer server.Close()

	t.Run("exhausted client semaphore does not block the poller", func(t *testing.T) {
		clientSem := semaphore.NewWeighted(1)
		require.True(t, clientSem.TryAcquire(1))
		be := NewBackend("be", server.URL, "", clientSem)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var res RPCRes
		require.NoError(t, be.ForwardPollerRPC(ctx, &res, "1", "eth_chainId"))
	})

	t.Run("exhausted poller semaphore does not block client traffic", func(t *testing.T) {
		be := NewBackend("be", server.URL, "", semaphore.NewWeighted(10))
		for i := 0; i < defaultPollerConcurrencyLimit; i++ {
			require.True(t, be.pollerClient.sem.TryAcquire(1))
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := be.doForward(ctx, []*RPCReq{{ID: []byte("1"), Method: "eth_chainId"}}, false)
		require.NoError(t, err)
		require.NotNil(t, res)
	})
}

func TestWithPollerConcurrencyLimit(t *testing.T) {
	t.Run("overrides the default limit", func(t *testing.T) {
		be := NewBackend("be", "http://127.0.0.1:1", "", nil, WithPollerConcurrencyLimit(2))
		require.True(t, be.pollerClient.sem.TryAcquire(2))
		require.False(t, be.pollerClient.sem.TryAcquire(1))
	})

	t.Run("non-positive limit is a no-op", func(t *testing.T) {
		be := NewBackend("be", "http://127.0.0.1:1", "", nil, WithPollerConcurrencyLimit(0))
		require.True(t, be.pollerClient.sem.TryAcquire(defaultPollerConcurrencyLimit))
	})
}

// Options applied after construction reach pollerClient too.
func TestOverrideKeepsPollerClientInSync(t *testing.T) {
	be := NewBackend("be", "http://127.0.0.1:1", "", nil)
	be.Override(WithDialTimeout(time.Second), WithTimeout(3*time.Second))

	require.NotNil(t, be.client.Transport)
	require.Same(t, be.client.Transport, be.pollerClient.Transport)
	require.Equal(t, 3*time.Second, be.pollerClient.Timeout)
}

func TestWithHealthWindow(t *testing.T) {
	t.Run("a slow sample stops failing IsHealthy once it ages out of the window", func(t *testing.T) {
		be := NewBackend("be", "http://127.0.0.1:1", "", nil, WithHealthWindow(time.Second), WithMaxLatencyThreshold(10*time.Second))
		be.latencySlidingWindow.Add(float64(30 * time.Second))
		require.False(t, be.IsHealthy())
		require.Eventually(t, be.IsHealthy, 5*time.Second, 50*time.Millisecond)
	})

	t.Run("windows under 1s keep the default", func(t *testing.T) {
		be := NewBackend("be", "http://127.0.0.1:1", "", nil)
		def := be.latencySlidingWindow
		be.Override(WithHealthWindow(500 * time.Millisecond))
		require.Same(t, def, be.latencySlidingWindow)
	})
}
