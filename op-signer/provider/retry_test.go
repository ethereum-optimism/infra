package provider

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubProvider runs one behavior per call, in order. A nil behavior blocks until the context ends,
// like a KMS call that stalls on a slow backend task.
type stubProvider struct {
	calls     atomic.Int32
	behaviors []func(ctx context.Context) ([]byte, error)
}

func (s *stubProvider) next(ctx context.Context) ([]byte, error) {
	i := int(s.calls.Add(1)) - 1
	if i >= len(s.behaviors) || s.behaviors[i] == nil {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.behaviors[i](ctx)
}

func (s *stubProvider) SignDigest(ctx context.Context, _ string, _ []byte) ([]byte, error) {
	return s.next(ctx)
}

func (s *stubProvider) GetPublicKey(ctx context.Context, _ string) ([]byte, error) {
	return s.next(ctx)
}

func succeed(result []byte) func(context.Context) ([]byte, error) {
	return func(context.Context) ([]byte, error) { return result, nil }
}

func timeoutCount(operation, result string) float64 {
	registry := prometheus.NewRegistry()
	registry.MustRegister(MetricKMSAttemptTimeoutsTotal)
	families, err := registry.Gather()
	if err != nil {
		panic(err)
	}
	for _, family := range families {
		for _, m := range family.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["operation"] == operation && labels["result"] == result {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func TestWithRetry_DisabledReturnsInnerProvider(t *testing.T) {
	inner := &stubProvider{}
	p := WithRetry(log.Root(), inner, RetryConfig{AttemptTimeout: 0, MaxAttempts: 3})
	assert.Same(t, inner, p)
}

func TestWithRetry_CreatesSeriesAtZero(t *testing.T) {
	WithRetry(log.Root(), &stubProvider{}, RetryConfig{AttemptTimeout: time.Second, MaxAttempts: 3})

	registry := prometheus.NewRegistry()
	registry.MustRegister(MetricKMSAttemptTimeoutsTotal)
	families, err := registry.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)
	assert.Len(t, families[0].GetMetric(), 4, "sign_digest and get_public_key, each with retried and exhausted")
}

func TestWithRetry_RetriesStalledAttempt(t *testing.T) {
	inner := &stubProvider{behaviors: []func(context.Context) ([]byte, error){
		nil, // first attempt stalls
		succeed([]byte("sig")),
	}}
	p := WithRetry(log.Root(), inner, RetryConfig{AttemptTimeout: 20 * time.Millisecond, MaxAttempts: 3})
	retriedBefore := timeoutCount("sign_digest", "retried")

	start := time.Now()
	sig, err := p.SignDigest(context.Background(), "key", []byte("digest"))

	require.NoError(t, err)
	assert.Equal(t, []byte("sig"), sig)
	assert.Equal(t, int32(2), inner.calls.Load())
	assert.Less(t, time.Since(start), time.Second, "the stalled attempt must end at the attempt timeout")
	assert.Equal(t, retriedBefore+1, timeoutCount("sign_digest", "retried"))
}

func TestWithRetry_GivesUpAfterMaxAttempts(t *testing.T) {
	inner := &stubProvider{} // every attempt stalls
	p := WithRetry(log.Root(), inner, RetryConfig{AttemptTimeout: 10 * time.Millisecond, MaxAttempts: 3})
	retriedBefore := timeoutCount("sign_digest", "retried")
	exhaustedBefore := timeoutCount("sign_digest", "exhausted")

	sig, err := p.SignDigest(context.Background(), "key", []byte("digest"))

	require.Error(t, err)
	assert.Nil(t, sig)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, int32(3), inner.calls.Load())
	assert.Equal(t, retriedBefore+2, timeoutCount("sign_digest", "retried"))
	assert.Equal(t, exhaustedBefore+1, timeoutCount("sign_digest", "exhausted"))
}

func TestWithRetry_DoesNotRetryOtherErrors(t *testing.T) {
	permissionDenied := errors.New("permission denied")
	inner := &stubProvider{behaviors: []func(context.Context) ([]byte, error){
		func(context.Context) ([]byte, error) { return nil, permissionDenied },
		succeed([]byte("sig")),
	}}
	p := WithRetry(log.Root(), inner, RetryConfig{AttemptTimeout: time.Second, MaxAttempts: 3})

	_, err := p.SignDigest(context.Background(), "key", []byte("digest"))

	assert.ErrorIs(t, err, permissionDenied)
	assert.Equal(t, int32(1), inner.calls.Load())
}

func TestWithRetry_StopsWhenCallerDeadlineEnds(t *testing.T) {
	inner := &stubProvider{} // every attempt stalls
	p := WithRetry(log.Root(), inner, RetryConfig{AttemptTimeout: time.Second, MaxAttempts: 3})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := p.SignDigest(ctx, "key", []byte("digest"))

	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, int32(1), inner.calls.Load(), "no retry after the caller's deadline")
	assert.Less(t, time.Since(start), 500*time.Millisecond)
}

func TestWithRetry_StopsWhenCallerCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	inner := &stubProvider{behaviors: []func(context.Context) ([]byte, error){
		func(ctx context.Context) ([]byte, error) {
			cancel()
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}}
	p := WithRetry(log.Root(), inner, RetryConfig{AttemptTimeout: time.Second, MaxAttempts: 3})

	_, err := p.SignDigest(ctx, "key", []byte("digest"))

	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int32(1), inner.calls.Load())
}

func TestWithRetry_GetPublicKey(t *testing.T) {
	inner := &stubProvider{behaviors: []func(context.Context) ([]byte, error){
		nil,
		succeed([]byte("pub")),
	}}
	p := WithRetry(log.Root(), inner, RetryConfig{AttemptTimeout: 20 * time.Millisecond, MaxAttempts: 2})
	retriedBefore := timeoutCount("get_public_key", "retried")

	pub, err := p.GetPublicKey(context.Background(), "key")

	require.NoError(t, err)
	assert.Equal(t, []byte("pub"), pub)
	assert.Equal(t, retriedBefore+1, timeoutCount("get_public_key", "retried"))
}

func TestRetryConfig_Check(t *testing.T) {
	tests := []struct {
		name    string
		cfg     RetryConfig
		wantErr bool
	}{
		{"disabled", RetryConfig{AttemptTimeout: 0, MaxAttempts: 0}, false},
		{"enabled", RetryConfig{AttemptTimeout: time.Second, MaxAttempts: 3}, false},
		{"single attempt", RetryConfig{AttemptTimeout: time.Second, MaxAttempts: 1}, false},
		{"negative timeout", RetryConfig{AttemptTimeout: -time.Second, MaxAttempts: 3}, true},
		{"no attempts", RetryConfig{AttemptTimeout: time.Second, MaxAttempts: 0}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Check()
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
