package integration_tests

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis"
	"github.com/ethereum-optimism/infra/proxyd"
	"github.com/stretchr/testify/require"
)

// TestFrontendRateLimitDedicatedRedis checks that [rate_limit.redis] keeps the
// rate-limit counters off the shared [redis] instance, so a failing cache Redis
// does not turn every request into an over-limit error.
func TestFrontendRateLimitDedicatedRedis(t *testing.T) {
	shared, err := miniredis.Run()
	require.NoError(t, err)
	defer shared.Close()
	limiter, err := miniredis.Run()
	require.NoError(t, err)
	defer limiter.Close()

	goodBackend := NewMockBackend(BatchedResponseHandler(200, goodResponse))
	defer goodBackend.Close()

	t.Setenv("GOOD_BACKEND_RPC_URL", goodBackend.URL())
	t.Setenv("REDIS_URL", fmt.Sprintf("redis://%s", shared.Addr()))
	t.Setenv("RATE_LIMIT_REDIS_URL", fmt.Sprintf("redis://%s", limiter.Addr()))

	config := ReadConfig("frontend_rate_limit_dedicated_redis")
	_, shutdown, err := proxyd.Start(config)
	require.NoError(t, err)
	defer shutdown()

	client := NewProxydClient("http://127.0.0.1:8545")
	_, codes := spamReqs(t, client, ethChainID, 429, 3)
	require.Equal(t, 2, codes[200])
	require.Equal(t, 1, codes[429])

	require.NotEmpty(t, limiter.Keys())
	for _, k := range limiter.Keys() {
		require.True(t, strings.HasPrefix(k, "rate_limit:"), "unexpected key %q in rate limit redis", k)
	}
	require.NotEmpty(t, shared.Keys(), "cache entries should stay on the shared redis")
	for _, k := range shared.Keys() {
		require.False(t, strings.HasPrefix(k, "rate_limit:"), "rate limit key %q in shared redis", k)
	}

	// With the shared Redis gone, the cache fails but the limiter keeps working.
	shared.Close()
	time.Sleep(time.Second)
	_, codes = spamReqs(t, client, ethChainID, 429, 3)
	require.Equal(t, 2, codes[200])
	require.Equal(t, 1, codes[429])
}

func TestFrontendRateLimitDedicatedRedisRequiresUseRedis(t *testing.T) {
	goodBackend := NewMockBackend(BatchedResponseHandler(200, goodResponse))
	defer goodBackend.Close()

	t.Setenv("GOOD_BACKEND_RPC_URL", goodBackend.URL())
	t.Setenv("REDIS_URL", "redis://127.0.0.1:1")
	t.Setenv("RATE_LIMIT_REDIS_URL", "redis://127.0.0.1:1")

	config := ReadConfig("frontend_rate_limit_dedicated_redis")
	config.Redis.URL = ""
	config.RateLimit.UseRedis = false
	_, _, err := proxyd.Start(config)
	require.ErrorContains(t, err, "rate_limit.redis requires use_redis")
}
