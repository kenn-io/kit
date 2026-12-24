package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"golang.org/x/sync/semaphore"
)

var daemonLocks sync.Map

// StartLockHeld reports whether an exclusive start lock prevents a shared
// observation. Observers coexist and leave missing paths absent. The result is
// advisory; acquire the start lock before making a launch decision.
func (s RuntimeStore) StartLockHeld(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	path, err := s.startLockPath()
	if err != nil {
		return false, err
	}
	lock := flock.New(path, flock.SetFlag(os.O_RDONLY))
	acquired, err := lock.TryRLock()
	closeErr := lock.Close()
	if errors.Is(err, os.ErrNotExist) {
		return false, errors.Join(ctx.Err(), closeErr)
	}
	if err := errors.Join(err, closeErr, ctx.Err()); err != nil {
		return false, err
	}
	return !acquired, nil
}

// daemonLockRetryDelay is the poll interval; the caller context bounds total wait.
const daemonLockRetryDelay = 50 * time.Millisecond

type daemonLock struct {
	local *semaphore.Weighted
	file  *flock.Flock
}

// AcquireStartLock serializes discovery, replacement, and daemon launch for a
// runtime store. The caller must invoke the returned release function.
func (s RuntimeStore) AcquireStartLock(ctx context.Context) (func(), error) {
	path, err := s.LockPath()
	if err != nil {
		return nil, err
	}
	return acquireDaemonLock(ctx, path, "acquire daemon start lock", s.validateFiles())
}

// TryAcquireStartLock attempts to acquire the same lock as AcquireStartLock
// without waiting for a holder. On success, acquired is true and the caller
// must call release exactly once, after any application-owned state cleanup.
// With contention, including another goroutine in this process, it returns
// nil, false, nil. An error means the lock state could not be determined.
//
// For a probe, release immediately after acquisition. The result is advisory
// once released; acquire again before making a launch decision. This method
// does not identify the holder, inspect startup snapshots, retry errors, or
// remove lock files. Callers that distinguish their own startup from other
// holders must track their retained release function themselves.
//
// The context is checked before acquisition; filesystem operations themselves
// are synchronous and cannot be interrupted by cancellation.
func (s RuntimeStore) TryAcquireStartLock(ctx context.Context) (release func(), acquired bool, err error) {
	const action = "try acquire daemon start lock"
	if err := ctx.Err(); err != nil {
		return nil, false, fmt.Errorf("%s: %w", action, err)
	}
	path, err := s.LockPath()
	if err != nil {
		return nil, false, err
	}
	lock, err := getDaemonLock(path, action, s.validateFiles())
	if err != nil {
		return nil, false, err
	}
	if !lock.local.TryAcquire(1) {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		lock.local.Release(1)
		return nil, false, fmt.Errorf("%s: %w", action, err)
	}
	locked, err := lock.file.TryLock()
	if err != nil || !locked {
		lock.local.Release(1)
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", action, err)
		}
		return nil, false, nil
	}
	return lock.release, true, nil
}

// AcquireOwnerLock grants exclusive writable ownership for the lifetime of a
// daemon. The caller must retain the lock until server teardown is complete.
func (s RuntimeStore) AcquireOwnerLock(ctx context.Context) (func(), error) {
	prefix, err := s.validatePrefix()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(s.Dir, prefix+".lock.owner")
	if err := s.prepareFile(path); err != nil {
		return nil, err
	}
	return acquireDaemonLock(ctx, path, "acquire daemon owner lock", s.validateFiles())
}

// getDaemonLock skips directory repair when validated reports that a
// runtime store already checked or repaired the directory and lock file.
func getDaemonLock(lockPath, action string, validated bool) (*daemonLock, error) {
	if lockPath == "" {
		return nil, fmt.Errorf("%s: empty daemon lock path", action)
	}
	if !filepath.IsAbs(lockPath) {
		return nil, fmt.Errorf("%s: daemon lock path %q must be absolute", action, lockPath)
	}
	if !validated {
		if err := ensurePrivateRuntimeDir(filepath.Dir(lockPath)); err != nil {
			return nil, fmt.Errorf("prepare daemon lock dir: %w", err)
		}
	}
	file, err := newLockFile(lockPath)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	value, _ := daemonLocks.LoadOrStore(lockPath, &daemonLock{
		local: semaphore.NewWeighted(1),
		file:  file,
	})
	return value.(*daemonLock), nil
}

func acquireDaemonLock(ctx context.Context, lockPath, action string, validated bool) (func(), error) {
	lock, err := getDaemonLock(lockPath, action, validated)
	if err != nil {
		return nil, err
	}
	if err := lock.local.Acquire(ctx, 1); err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	locked, err := lock.file.TryLockContext(ctx, daemonLockRetryDelay)
	if err != nil {
		lock.local.Release(1)
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	if !locked {
		lock.local.Release(1)
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%s: %w", action, err)
		}
		return nil, errors.New(action + ": lock not acquired")
	}
	return lock.release, nil
}

func (lock *daemonLock) release() {
	_ = lock.file.Unlock()
	lock.local.Release(1)
}
