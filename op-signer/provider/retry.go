package provider

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	// MinAttemptTimeout is the shortest allowed attempt timeout. A shorter one cuts healthy KMS calls.
	MinAttemptTimeout = 100 * time.Millisecond
	// MaxMaxAttempts is the highest allowed number of attempts. More attempts only add KMS load in an outage.
	MaxMaxAttempts = 10
)

// MetricKMSAttemptTimeoutsTotal counts KMS attempts that exceeded the per-attempt timeout.
// result="retried": op-signer started another attempt. result="exhausted": it was the last allowed attempt.
var MetricKMSAttemptTimeoutsTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "signer_kms_attempt_timeouts_total",
		Help: "Number of KMS attempts that exceeded the per-attempt timeout. An attempt also times out when the " +
			"KMS client's own retries of fast errors (for example Unavailable or throttling) use up the attempt time.",
	},
	[]string{"result"},
)

// MetricKMSCallsWithTimeoutTotal counts KMS calls that had at least one timed-out attempt, by final outcome.
// outcome="succeeded": a later attempt returned a result. outcome="failed": the last attempt timed out, or a
// later attempt returned another error. outcome="caller_ended": the client cancelled or its deadline ended.
var MetricKMSCallsWithTimeoutTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "signer_kms_calls_with_timeout_total",
		Help: "Number of KMS calls that had at least one timed-out attempt, by final outcome.",
	},
	[]string{"outcome"},
)

// RetryConfig controls the per-attempt timeout of KMS calls.
//
// A single KMS call can stall on one slow backend task while other calls stay fast. Without a
// per-attempt timeout, a stalled call holds the request until the client gives up. With a per-attempt
// timeout, op-signer cancels the stalled attempt and starts a new one, which usually lands on a healthy
// backend task.
//
// For the GCP and AWS providers, one signing attempt covers two KMS calls in a row: GetPublicKey, then
// the sign call. The LOCAL provider ignores the context, so the timeout has no effect there.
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
	if !c.Enabled() {
		return nil
	}
	if c.AttemptTimeout < MinAttemptTimeout {
		return fmt.Errorf("KMS attempt timeout must be 0 (off) or at least %s, got %s", MinAttemptTimeout, c.AttemptTimeout)
	}
	if c.MaxAttempts < 1 || c.MaxAttempts > MaxMaxAttempts {
		return fmt.Errorf("KMS max attempts must be between 1 and %d when the attempt timeout is set, got %d", MaxMaxAttempts, c.MaxAttempts)
	}
	return nil
}

type retryMetrics struct {
	attemptTimeouts  *prometheus.CounterVec
	callsWithTimeout *prometheus.CounterVec
}

type retryingSignatureProvider struct {
	logger  log.Logger
	inner   SignatureProvider
	cfg     RetryConfig
	metrics retryMetrics
}

// WithRetry wraps a SignatureProvider so that each call gets cfg.AttemptTimeout per attempt and up to
// cfg.MaxAttempts attempts. It returns inner unchanged when the timeout is disabled.
//
// Only an attempt that hits its own timeout is retried. Other errors, and a caller that cancelled or ran
// out of time, return at once. Retrying is safe because signing has no side effects: a new attempt only
// produces another valid signature of the same digest.
func WithRetry(logger log.Logger, inner SignatureProvider, cfg RetryConfig) SignatureProvider {
	return withRetry(logger, inner, cfg, retryMetrics{
		attemptTimeouts:  MetricKMSAttemptTimeoutsTotal,
		callsWithTimeout: MetricKMSCallsWithTimeoutTotal,
	})
}

func withRetry(logger log.Logger, inner SignatureProvider, cfg RetryConfig, metrics retryMetrics) SignatureProvider {
	if !cfg.Enabled() {
		return inner
	}
	// Create every series at zero, so that alerts with increase() see the first event.
	for _, result := range []string{"retried", "exhausted"} {
		metrics.attemptTimeouts.WithLabelValues(result)
	}
	for _, outcome := range []string{"succeeded", "failed", "caller_ended"} {
		metrics.callsWithTimeout.WithLabelValues(outcome)
	}
	return &retryingSignatureProvider{logger: logger, inner: inner, cfg: cfg, metrics: metrics}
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
				p.metrics.callsWithTimeout.WithLabelValues("succeeded").Inc()
				p.logger.Info("KMS call succeeded after retry", "operation", operation, "key", keyName, "attempt", attempt)
			}
			return result, nil
		}
		// The caller cancelled or its deadline ended: stop, whatever this attempt did.
		if ctx.Err() != nil {
			if attempt > 1 {
				p.metrics.callsWithTimeout.WithLabelValues("caller_ended").Inc()
				return nil, fmt.Errorf("KMS %s stopped by the caller in attempt %d, after %d timed-out attempts: %w", operation, attempt, attempt-1, err)
			}
			return nil, err
		}
		// Another error: return it, retrying does not help.
		if !attemptTimedOut {
			if attempt > 1 {
				p.metrics.callsWithTimeout.WithLabelValues("failed").Inc()
				return nil, fmt.Errorf("KMS %s failed in attempt %d, after %d timed-out attempts: %w", operation, attempt, attempt-1, err)
			}
			return nil, err
		}

		outcome := "retried"
		if attempt == p.cfg.MaxAttempts {
			outcome = "exhausted"
		}
		p.metrics.attemptTimeouts.WithLabelValues(outcome).Inc()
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
	p.metrics.callsWithTimeout.WithLabelValues("failed").Inc()
	return nil, fmt.Errorf("KMS %s timed out in all %d attempts of %s: %w", operation, p.cfg.MaxAttempts, p.cfg.AttemptTimeout, err)
}
