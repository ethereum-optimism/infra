package provider

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/kms/apiv1/kmspb"
	"github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gomock "github.com/golang/mock/gomock"
	gax "github.com/googleapis/gax-go/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"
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

func newTestMetrics() retryMetrics {
	return retryMetrics{
		attemptTimeouts:  prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_attempt_timeouts_total"}, []string{"result"}),
		callsWithTimeout: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_calls_with_timeout_total"}, []string{"outcome"}),
	}
}

// counts returns every series of vec as label value to counter value.
func counts(t *testing.T, vec *prometheus.CounterVec) map[string]float64 {
	t.Helper()
	registry := prometheus.NewRegistry()
	registry.MustRegister(vec)
	families, err := registry.Gather()
	require.NoError(t, err)
	out := map[string]float64{}
	for _, family := range families {
		for _, m := range family.GetMetric() {
			require.Len(t, m.GetLabel(), 1)
			out[m.GetLabel()[0].GetValue()] = m.GetCounter().GetValue()
		}
	}
	return out
}

func TestWithRetry_DisabledReturnsInnerProvider(t *testing.T) {
	inner := &stubProvider{}
	p := WithRetry(log.Root(), inner, RetryConfig{AttemptTimeout: 0, MaxAttempts: 3})
	assert.Same(t, inner, p)
}

func TestWithRetry_CreatesSeriesAtZero(t *testing.T) {
	metrics := newTestMetrics()
	withRetry(log.Root(), &stubProvider{}, RetryConfig{AttemptTimeout: time.Second, MaxAttempts: 3}, metrics)

	assert.Equal(t, map[string]float64{"retried": 0, "exhausted": 0}, counts(t, metrics.attemptTimeouts))
	assert.Equal(t, map[string]float64{"succeeded": 0, "failed": 0, "caller_ended": 0}, counts(t, metrics.callsWithTimeout))
}

func TestWithRetry_RetriesStalledAttempt(t *testing.T) {
	inner := &stubProvider{behaviors: []func(context.Context) ([]byte, error){
		nil, // first attempt stalls
		succeed([]byte("sig")),
	}}
	metrics := newTestMetrics()
	timeout := 50 * time.Millisecond
	p := withRetry(log.Root(), inner, RetryConfig{AttemptTimeout: timeout, MaxAttempts: 3}, metrics)

	start := time.Now()
	sig, err := p.SignDigest(context.Background(), "key", []byte("digest"))
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.Equal(t, []byte("sig"), sig)
	assert.Equal(t, int32(2), inner.calls.Load())
	assert.GreaterOrEqual(t, elapsed, timeout, "the stalled attempt must last the configured attempt timeout")
	assert.Less(t, elapsed, time.Second, "the stalled attempt must end at the attempt timeout")
	assert.Equal(t, float64(1), counts(t, metrics.attemptTimeouts)["retried"])
	assert.Equal(t, float64(1), counts(t, metrics.callsWithTimeout)["succeeded"])
}

func TestWithRetry_GivesUpAfterMaxAttempts(t *testing.T) {
	inner := &stubProvider{} // every attempt stalls
	metrics := newTestMetrics()
	p := withRetry(log.Root(), inner, RetryConfig{AttemptTimeout: 10 * time.Millisecond, MaxAttempts: 3}, metrics)

	sig, err := p.SignDigest(context.Background(), "key", []byte("digest"))

	require.Error(t, err)
	assert.Nil(t, sig)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, int32(3), inner.calls.Load())
	assert.Equal(t, map[string]float64{"retried": 2, "exhausted": 1}, counts(t, metrics.attemptTimeouts))
	assert.Equal(t, float64(1), counts(t, metrics.callsWithTimeout)["failed"])
}

func TestWithRetry_SingleAttempt(t *testing.T) {
	inner := &stubProvider{} // the attempt stalls
	metrics := newTestMetrics()
	p := withRetry(log.Root(), inner, RetryConfig{AttemptTimeout: 10 * time.Millisecond, MaxAttempts: 1}, metrics)

	_, err := p.SignDigest(context.Background(), "key", []byte("digest"))

	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, int32(1), inner.calls.Load())
	assert.Equal(t, map[string]float64{"retried": 0, "exhausted": 1}, counts(t, metrics.attemptTimeouts))
	assert.Equal(t, float64(1), counts(t, metrics.callsWithTimeout)["failed"])
}

func TestWithRetry_DoesNotRetryOtherErrors(t *testing.T) {
	permissionDenied := errors.New("permission denied")
	inner := &stubProvider{behaviors: []func(context.Context) ([]byte, error){
		func(context.Context) ([]byte, error) { return nil, permissionDenied },
		succeed([]byte("sig")),
	}}
	metrics := newTestMetrics()
	p := withRetry(log.Root(), inner, RetryConfig{AttemptTimeout: time.Second, MaxAttempts: 3}, metrics)

	_, err := p.SignDigest(context.Background(), "key", []byte("digest"))

	assert.ErrorIs(t, err, permissionDenied)
	assert.Equal(t, int32(1), inner.calls.Load())
	assert.Equal(t, map[string]float64{"retried": 0, "exhausted": 0}, counts(t, metrics.attemptTimeouts))
	assert.Equal(t, map[string]float64{"succeeded": 0, "failed": 0, "caller_ended": 0}, counts(t, metrics.callsWithTimeout))
}

func TestWithRetry_OtherErrorAfterTimeout(t *testing.T) {
	permissionDenied := errors.New("permission denied")
	inner := &stubProvider{behaviors: []func(context.Context) ([]byte, error){
		nil, // first attempt stalls
		func(context.Context) ([]byte, error) { return nil, permissionDenied },
	}}
	metrics := newTestMetrics()
	p := withRetry(log.Root(), inner, RetryConfig{AttemptTimeout: 10 * time.Millisecond, MaxAttempts: 3}, metrics)

	_, err := p.SignDigest(context.Background(), "key", []byte("digest"))

	assert.ErrorIs(t, err, permissionDenied)
	assert.ErrorContains(t, err, "after 1 timed-out attempts")
	assert.Equal(t, int32(2), inner.calls.Load())
	assert.Equal(t, float64(1), counts(t, metrics.callsWithTimeout)["failed"])
}

func TestWithRetry_StopsWhenCallerDeadlineEnds(t *testing.T) {
	inner := &stubProvider{} // every attempt stalls
	metrics := newTestMetrics()
	p := withRetry(log.Root(), inner, RetryConfig{AttemptTimeout: time.Second, MaxAttempts: 3}, metrics)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := p.SignDigest(ctx, "key", []byte("digest"))

	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, int32(1), inner.calls.Load(), "no retry after the caller's deadline")
	assert.Less(t, time.Since(start), 500*time.Millisecond)
	assert.Equal(t, map[string]float64{"retried": 0, "exhausted": 0}, counts(t, metrics.attemptTimeouts))
}

func TestWithRetry_CallerCancelsDuringRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inner := &stubProvider{behaviors: []func(context.Context) ([]byte, error){
		nil, // first attempt stalls and times out
		func(attemptCtx context.Context) ([]byte, error) {
			cancel() // the client goes away during the second attempt
			<-attemptCtx.Done()
			return nil, attemptCtx.Err()
		},
	}}
	metrics := newTestMetrics()
	p := withRetry(log.Root(), inner, RetryConfig{AttemptTimeout: 10 * time.Millisecond, MaxAttempts: 3}, metrics)

	_, err := p.SignDigest(ctx, "key", []byte("digest"))

	assert.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "stopped by the caller in attempt 2")
	assert.Equal(t, int32(2), inner.calls.Load())
	assert.Equal(t, float64(1), counts(t, metrics.attemptTimeouts)["retried"])
	assert.Equal(t, float64(1), counts(t, metrics.callsWithTimeout)["caller_ended"])
}

func TestWithRetry_GetPublicKey(t *testing.T) {
	inner := &stubProvider{behaviors: []func(context.Context) ([]byte, error){
		nil,
		succeed([]byte("pub")),
	}}
	metrics := newTestMetrics()
	p := withRetry(log.Root(), inner, RetryConfig{AttemptTimeout: 20 * time.Millisecond, MaxAttempts: 2}, metrics)

	pub, err := p.GetPublicKey(context.Background(), "key")

	require.NoError(t, err)
	assert.Equal(t, []byte("pub"), pub)
	assert.Equal(t, float64(1), counts(t, metrics.attemptTimeouts)["retried"])
}

// TestWithRetry_GCPProviderStalledGetPublicKey drives the real GCP provider through a mocked KMS client.
// The first attempt stalls in GetPublicKey, the second attempt signs.
func TestWithRetry_GCPProviderStalledGetPublicKey(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := NewMockGCPKMSClient(ctrl)
	gcp := NewGCPKMSSignatureProviderWithClient(log.Root(), mockClient)
	metrics := newTestMetrics()
	p := withRetry(log.Root(), gcp, RetryConfig{AttemptTimeout: 20 * time.Millisecond, MaxAttempts: 3}, metrics)

	keyName := "keyName"
	digest, _ := hexutil.Decode("0x8dabbae6d856bb7ab93bc35b74c1303975a3f70f942d033e8591a9f8c897ae42")
	derSignature, _ := hexutil.Decode("0x30450221008680faa49fd6653d273fb34393a47efac44b8f4a4de62bbe11a65ee53739e9bb0220350897677c32d67dc1e520d7458c5cca4a7fe49a3e9d74bdef1ec96836148661")
	pemPublicKey := []byte(GCPKMSPemPublicKey)
	getPublicKeyRequest := &kmspb.GetPublicKeyRequest{Name: keyName}

	gomock.InOrder(
		mockClient.EXPECT().GetPublicKey(gomock.Any(), getPublicKeyRequest).DoAndReturn(
			func(ctx context.Context, _ *kmspb.GetPublicKeyRequest, _ ...gax.CallOption) (*kmspb.PublicKey, error) {
				<-ctx.Done() // stalled backend task
				return nil, ctx.Err()
			},
		),
		mockClient.EXPECT().GetPublicKey(gomock.Any(), getPublicKeyRequest).Return(
			&kmspb.PublicKey{Pem: string(pemPublicKey), PemCrc32C: wrapperspb.Int64(int64(crc32c(pemPublicKey)))},
			nil,
		),
		mockClient.EXPECT().AsymmetricSign(gomock.Any(), createSignRequestFromDigest(keyName, digest)).Return(
			&kmspb.AsymmetricSignResponse{
				Name:                 keyName,
				Signature:            derSignature,
				VerifiedDigestCrc32C: true,
				SignatureCrc32C:      wrapperspb.Int64(int64(crc32c(derSignature))),
			},
			nil,
		),
	)

	signature, err := p.SignDigest(context.Background(), keyName, digest)

	require.NoError(t, err)
	publicKey, _ := decodePublicKeyPEM(pemPublicKey)
	want, _ := convertToCompactRecoverableSignature(derSignature, digest, publicKey)
	assert.Equal(t, want, signature)
	assert.Equal(t, float64(1), counts(t, metrics.attemptTimeouts)["retried"])
	assert.Equal(t, float64(1), counts(t, metrics.callsWithTimeout)["succeeded"])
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
		{"lowest timeout", RetryConfig{AttemptTimeout: MinAttemptTimeout, MaxAttempts: 3}, false},
		{"most attempts", RetryConfig{AttemptTimeout: time.Second, MaxAttempts: MaxMaxAttempts}, false},
		{"negative timeout", RetryConfig{AttemptTimeout: -time.Second, MaxAttempts: 3}, true},
		{"timeout too short", RetryConfig{AttemptTimeout: 5 * time.Millisecond, MaxAttempts: 3}, true},
		{"no attempts", RetryConfig{AttemptTimeout: time.Second, MaxAttempts: 0}, true},
		{"too many attempts", RetryConfig{AttemptTimeout: time.Second, MaxAttempts: MaxMaxAttempts + 1}, true},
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
