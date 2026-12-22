// Package renamebusy retries renames blocked by Windows file handles.
package renamebusy

import (
	"context"
	"errors"
	"time"

	"github.com/cenkalti/backoff/v7"

	"go.kenn.io/kit/atomicfile"
)

const (
	// DefaultTimeout bounds retries for one rename.
	DefaultTimeout = 2 * time.Second
	defaultPoll    = 5 * time.Millisecond
	dirPoll        = 50 * time.Millisecond
)

// Busy reports whether a Windows sharing violation caused err.
func Busy(err error) bool { return fileBusy(err) }

// Replace retries Windows sharing violations for timeout. It returns the last
// filesystem error. timeout must be positive; a nonpositive elapsed limit
// permits unlimited retries.
func Replace(oldpath, newpath string, timeout time.Duration) error {
	// No caller context: lock release and stale-lock reaping run this after
	// their caller is canceled, and timeout bounds the wait.
	return replace(context.Background(), oldpath, newpath, defaultPoll, timeout, fileBusy)
}

// ReplaceDir is Replace for a directory whose files another process, such as
// an antivirus scanner, may still hold open. Windows reports that as access
// denied, the same error as a lasting permission problem, so ReplaceDir retries
// both until timeout and then returns the last filesystem error. If ctx ends
// first, the error also wraps its cause.
func ReplaceDir(ctx context.Context, oldpath, newpath string, timeout time.Duration) error {
	return replace(ctx, oldpath, newpath, dirPoll, timeout, dirBusy)
}

func replace(ctx context.Context, oldpath, newpath string, poll, timeout time.Duration, busy func(error) bool) error {
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		err := atomicfile.Replace(oldpath, newpath)
		if err != nil && !busy(err) {
			return struct{}{}, backoff.Permanent(err)
		}
		return struct{}{}, err
	}, backoff.WithBackOff(backoff.NewConstantBackOff(poll)),
		backoff.WithMaxElapsedTime(timeout))
	if err == nil {
		return nil
	}
	retryErr := backoff.AsRetryError(err)
	if cause := context.Cause(ctx); cause != nil && errors.Is(retryErr.Cause, cause) {
		return errors.Join(cause, retryErr.LastErr)
	}
	return retryErr.LastErr
}
