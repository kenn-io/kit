// Package httpretry provides the retry policy for HTTP requests.
package httpretry

import (
	"compress/flate"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"
)

type Temporary struct {
	Err   error
	After time.Duration
}

func (e Temporary) Error() string { return e.Err.Error() }
func (e Temporary) Unwrap() error { return e.Err }
func (e Temporary) Timeout() bool {
	e2, ok := errors.AsType[interface {
		error
		Timeout() bool
	}](e.Err)
	return ok && e2.Timeout()
}

func Do[T any](ctx context.Context, op func() (T, error)) (T, error) {
	policy := backoff.NewExponentialBackOff()
	policy.InitialInterval = 500 * time.Millisecond
	policy.MaxInterval = 2 * time.Second
	value, err := backoff.Retry(ctx, func() (T, error) {
		value, err := op()
		var temporary Temporary
		if err != nil && errors.As(err, &temporary) {
			if temporary.After > 0 {
				return value, backoff.RetryAfter(temporary.After, err)
			}
			return value, err
		}
		if err != nil {
			return value, backoff.Permanent(err)
		}
		return value, nil
	}, backoff.WithBackOff(policy), backoff.WithMaxTries(4), backoff.WithMaxElapsedTime(0))
	if retryErr := backoff.AsRetryError(err); retryErr != nil {
		err = retryErr.LastErr
		if errors.Is(retryErr.Cause, backoff.ErrExhausted) {
			err = fmt.Errorf("gave up after 4 tries: %w", err)
		}
		if ctx.Err() != nil && errors.Is(retryErr.Cause, context.Cause(ctx)) {
			err = errors.Join(err, ctx.Err(), retryErr.Cause)
		}
	}
	return value, err
}

type Body struct{ io.ReadCloser }

func (b Body) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	_, corrupt := errors.AsType[flate.CorruptInputError](err)
	if err != nil && err != io.EOF && !corrupt && !errors.Is(err, gzip.ErrHeader) && !errors.Is(err, gzip.ErrChecksum) {
		return n, Temporary{Err: err}
	}
	return n, err
}

// Status classifies a response and honors its rate-limit headers. maxDelay limits
// the wait when positive; a zero limit leaves it to the caller's context.
func Status(res *http.Response, err error, maxDelay time.Duration) error {
	code := res.StatusCode
	delay := RetryAfter(res.Header.Get("Retry-After"))
	reset, resetErr := strconv.ParseInt(res.Header.Get("X-RateLimit-Reset"), 10, 64)
	limited := code == http.StatusForbidden && res.Header.Get("X-RateLimit-Remaining") == "0" && resetErr == nil
	if limited {
		delay = max(delay, max(0, time.Until(time.Unix(reset, 0))))
	}
	if code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500 && code <= 599 || code == http.StatusForbidden && res.Header.Get("Retry-After") != "" || limited {
		if maxDelay > 0 {
			delay = min(delay, maxDelay)
		}
		return Temporary{Err: err, After: delay}
	}
	return err
}

// RetryAfter parses an HTTP Retry-After value.
func RetryAfter(header string) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	seconds, err := strconv.ParseInt(header, 10, 64)
	if err == nil {
		return time.Duration(min(max(seconds, 0), int64((1<<63-1)/int64(time.Second)))) * time.Second
	}
	if errors.Is(err, strconv.ErrRange) && header[0] != '-' {
		return time.Duration(1<<63 - 1)
	}
	when, err := http.ParseTime(header)
	if err != nil {
		return 0
	}
	return max(0, time.Until(when))
}
