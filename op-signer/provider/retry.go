package provider

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/prometheus/client_golang/prometheus"
)

// MetricKMSAttemptTimeoutsTotal counts KMS attempts that hit the per-attempt timeout.
// result="retried" means op-signer started another attempt, result="exhausted" means it was the last one.
var MetricKMSAttemptTimeoutsTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "signer_kms_attempt_timeouts_total",
		Help: "Number of KMS attempts that exceeded the per-attempt timeout",
	},
	[]string{"operation", "result"},
)

// RetryConfig controls the per-attempt timeout of KMS calls.
//
// A single KMS call can stall on one slow backend task while other calls stay fast.
// Without a per-attempt timeout, such a call holds the request until the caller gives up.
// With a per-attempt timeout, op-signer cancels the stalled attempt and starts a new one,
// which usually lands on a healthy backend task.
type RetryConfig struct {
	// AttemptTimeout is the maximum duration of one attempt. Zero disables the timeout and the retries,
	// so each call is bounded only by the deadline of the incoming request.
	AttemptTimeout time.Duration
	// MaxAttempts is the maximum number of attempts per call when AttemptTimeout is set.
	MaxAttempts int
}

// Enabled reports whether calls get a per-attempt timeout and retries.
func (c RetryConfig) Enabled() bool {
	return c.AttemptTimeout > 0
}

// Check validates the configuration.
func (c RetryConfig) Check() error {
	if c.AttemptTimeout < 0 {
		return fmt.Errorf("KMS attempt timeout must not be negative, got %s", c.AttemptTimeout)
	}
	if c.Enabled() && c.MaxAttempts < 1 {
		return fmt.Errorf("KMS max attempts must be at least 1 when the attempt timeout is set, got %d", c.MaxAttempts)
	}
	return nil
}

type retryingSignatureProvider struct {
	logger log.Logger
	inner  SignatureProvider
	cfg    RetryConfig
}

// WithRetry wraps a SignatureProvider so that each call gets cfg.AttemptTimeout per attempt and up to
// cfg.MaxAttempts attempts. It returns inner unchanged when the timeout is disabled.
//
// Only an attempt that hits its own timeout is retried. Other errors, and a caller that cancelled or ran
// out of time, return at once. Retrying is safe because signing has no side effects: a new attempt only
// produces another valid signature of the same digest.
func WithRetry(logger log.Logger, inner SignatureProvider, cfg RetryConfig) SignatureProvider {
	if !cfg.Enabled() {
		return inner
	}
	// Create every series at zero, so that alerts with increase() see the first timeout.
	for _, operation := range []string{"sign_digest", "get_public_key"} {
		for _, result := range []string{"retried", "exhausted"} {
			MetricKMSAttemptTimeoutsTotal.WithLabelValues(operation, result)
		}
	}
	return &retryingSignatureProvider{logger: logger, inner: inner, cfg: cfg}
}

func (p *retryingSignatureProvider) SignDigest(ctx context.Context, keyName string, digest []byte) ([]byte, error) {
	return p.do(ctx, "sign_digest", keyName, func(attemptCtx context.Context) ([]byte, error) {
		return p.inner.SignDigest(attemptCtx, keyName, digest)
	})
}

func (p *retryingSignatureProvider) GetPublicKey(ctx context.Context, keyName string) ([]byte, error) {
	return p.do(ctx, "get_public_key", keyName, func(attemptCtx context.Context) ([]byte, error) {
		return p.inner.GetPublicKey(attemptCtx, keyName)
	})
}

func (p *retryingSignatureProvider) do(
	ctx context.Context,
	operation string,
	keyName string,
	call func(context.Context) ([]byte, error),
) ([]byte, error) {
	var err error
	for attempt := 1; attempt <= p.cfg.MaxAttempts; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, p.cfg.AttemptTimeout)
		start := time.Now()
		var result []byte
		result, err = call(attemptCtx)
		attemptTimedOut := errors.Is(attemptCtx.Err(), context.DeadlineExceeded)
		cancel()

		if err == nil {
			if attempt > 1 {
				p.logger.Info("KMS call succeeded after retry", "operation", operation, "key", keyName, "attempt", attempt)
			}
			return result, nil
		}
		// Retry only when this attempt ran out of its own time and the caller still waits.
		if !attemptTimedOut || ctx.Err() != nil {
			return nil, err
		}

		outcome := "retried"
		if attempt == p.cfg.MaxAttempts {
			outcome = "exhausted"
		}
		MetricKMSAttemptTimeoutsTotal.WithLabelValues(operation, outcome).Inc()
		p.logger.Warn("KMS attempt timed out",
			"operation", operation,
			"key", keyName,
			"attempt", attempt,
			"max_attempts", p.cfg.MaxAttempts,
			"attempt_timeout", p.cfg.AttemptTimeout,
			"duration", time.Since(start),
			"err", err,
		)
	}
	return nil, fmt.Errorf("KMS %s timed out in all %d attempts of %s: %w", operation, p.cfg.MaxAttempts, p.cfg.AttemptTimeout, err)
}
