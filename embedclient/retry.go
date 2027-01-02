package embedclient

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/cenkalti/backoff/v7"
)

// Retry configures retries of failures that may succeed later. The zero
// value retries only local Kennembed backpressure until the context ends.
// Set MaxAttempts to 1 to disable retries. A nonzero policy applies to
// every provider, including Kennembed. Only retryable HTTP responses and
// transport failures qualify. A Retry-After delay takes precedence over
// exponential backoff.
type Retry struct {
	// MaxAttempts includes the first try. A nonzero policy with a value of
	// one or less retries only when RetryRateLimits applies.
	MaxAttempts int
	// InitialBackoff is the wait before the first retry. Later retries grow
	// it exponentially with jitter. Zero uses 500ms.
	InitialBackoff time.Duration
	// MaxBackoff caps the growing backoff before jitter, so one wait can
	// reach 1.5 times this value. Zero uses 30s.
	MaxBackoff time.Duration
	// MaxRetryAfter caps how long a provider's Retry-After can make a retry
	// wait. Zero uses 60s.
	MaxRetryAfter time.Duration
	// RetryRateLimits keeps retrying rate-limit 429 responses until the call
	// succeeds or its context ends. These do not count toward MaxAttempts.
	// A 429 reporting a spent balance or daily quota still counts toward MaxAttempts.
	RetryRateLimits bool
}

// retryCall runs call until it succeeds, fails with an error that a retry cannot
// fix, runs out of attempts, or ctx ends.
func retryCall[T any](ctx context.Context, r Retry, splitTimeout bool, call func() (T, error)) (T, error) {
	var zero T

	policy := backoff.NewExponentialBackOff()
	policy.InitialInterval = cmp.Or(r.InitialBackoff, 500*time.Millisecond)
	policy.MaxInterval = cmp.Or(r.MaxBackoff, 30*time.Second)
	maxRetryAfter := cmp.Or(r.MaxRetryAfter, 60*time.Second)
	// failures counts the failures that spend MaxAttempts.
	failures := 0
	spent := func() bool {
		failures++
		return failures >= max(r.MaxAttempts, 1)
	}

	value, err := backoff.Retry(ctx, func() (T, error) {
		value, err := call()
		if err == nil {
			return value, nil
		}
		if apiErr, ok := errors.AsType[*APIError](err); ok {
			if !apiErr.Retryable() || errors.Is(err, ErrInvalidVector) {
				return zero, backoff.Permanent(err)
			}
			_, localBusy := errors.AsType[*kennembedBusyError](err)
			retryLimit := r.RetryRateLimits || (r == (Retry{}) && localBusy)
			if (!retryLimit || apiErr.Reason != ReasonRateLimited) && spent() {
				return zero, backoff.Permanent(err)
			}
			if apiErr.RetryAfter > 0 {
				return zero, backoff.RetryAfter(min(apiErr.RetryAfter, maxRetryAfter), err)
			}
			return zero, err
		}
		if _, ok := errors.AsType[*TransportError](err); ok {
			if splitTimeout && splittableTimeout(err) {
				return zero, backoff.Permanent(err)
			}
			if spent() {
				return zero, backoff.Permanent(err)
			}
			return zero, err
		}
		return zero, backoff.Permanent(err)
	},
		backoff.WithBackOff(policy),
		backoff.WithMaxElapsedTime(0),
	)
	// Report the provider's error as the call would without retries, joined
	// with the context error when the context ended the retries.
	if retryErr := backoff.AsRetryError(err); retryErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return zero, errors.Join(publicError(retryErr.LastErr), ctxErr)
		}
		return zero, retryErr.LastErr
	}
	return value, err
}
