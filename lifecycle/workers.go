package lifecycle

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/fx"
)

// WorkerState is where a worker is in its life.
type WorkerState string

const (
	// WorkerPending is a worker that is not running yet: one added while the
	// group holds its workers, or a name recorded with Pending.
	WorkerPending WorkerState = "pending"
	// WorkerRunning is a worker whose function has not returned.
	WorkerRunning WorkerState = "running"
	// WorkerCompleted is a worker that returned no error before the group
	// began to stop.
	WorkerCompleted WorkerState = "completed"
	// WorkerFailed is a worker that returned an error or panicked.
	WorkerFailed WorkerState = "failed"
	// WorkerCancelled is a worker that ended because its context was
	// canceled or because the group began to stop. It returned an error that
	// wraps context.Canceled, returned no error after the group began to
	// stop, or was still pending when the group began to stop.
	WorkerCancelled WorkerState = "cancelled"
)

// WorkerSnapshot is a copy of one worker's state.
type WorkerSnapshot struct {
	Name  string
	State WorkerState
	// Reason says why a pending worker is not running yet.
	Reason string
	// StartedAt is zero until the worker runs.
	StartedAt time.Time
	// FinishedAt is zero until the worker has returned, or has been dropped
	// without running.
	FinishedAt time.Time
	// Err is what a failed worker returned, or a *PanicError when it
	// panicked. A cancelled worker keeps the error it returned. That is
	// usually only context.Canceled, and is worth showing when it carries
	// more than the cancellation. It is nil in every other state.
	Err error
}

// PanicError is the failure of a worker that panicked.
type PanicError struct {
	// Value is what the worker passed to panic.
	Value any
	// Stack is the stack of the worker's goroutine at the panic.
	Stack []byte
}

func (e *PanicError) Error() string { return fmt.Sprintf("panic: %v", e.Value) }

// heldReason is the reason of a worker added while the group holds its
// workers.
const heldReason = "held until the application starts"

// Workers owns an application's background goroutines so that none outlives
// the dependencies it uses.
//
// A worker runs until the context its function was built with ends. Workers
// does not cancel that context: the application cancels it in a stop hook
// registered after Attach, which therefore runs before the workers are joined.
//
// Workers records what became of each worker and Snapshot reports it. A worker
// that returns an error or panics is recorded as failed and logged, and the
// other workers keep running. What a failure means is the application's
// decision: it can ignore the failure, or wait on Failure and stop.
type Workers struct {
	mu       sync.Mutex
	holding  bool
	stopping bool
	// workers has one entry for each name, and one more for each further
	// worker that runs under a name while that name is already running.
	workers []*worker
	active  int
	idle    chan struct{} // closed while no worker is running
	logger  *slog.Logger
	failed  chan struct{} // closed once a worker has failed
	failure error         // the first failure
}

type worker struct {
	WorkerSnapshot

	// run is the function of a held worker. It is nil in every other worker.
	run func() error
}

// NewWorkers returns a group whose workers start as soon as they are added.
func NewWorkers() *Workers {
	idle := make(chan struct{})
	close(idle)
	return &Workers{idle: idle, failed: make(chan struct{})}
}

// SetLogger sets where failed workers are logged. Without it, and for a nil
// logger, they are logged to slog.Default.
func (w *Workers) SetLogger(logger *slog.Logger) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.logger = logger
}

// Hold defers the workers added from now on until the hook Attach registers
// starts them.
// An application holds its workers while it is being built so that none
// starts before startup has succeeded.
func (w *Workers) Hold() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.stopping {
		w.holding = true
	}
}

// Go adds a worker. It reports false, without running the worker, once the
// group has begun to stop.
func (w *Workers) Go(name string, run func()) bool {
	if run == nil {
		return false
	}
	return w.add(name, func() error {
		run()
		return nil
	})
}

// GoErr adds a worker whose function reports how it ended. A worker that
// returns an error that does not wrap context.Canceled is recorded as failed.
// Like Go, it reports false, without running the worker, once the group has
// begun to stop.
func (w *Workers) GoErr(name string, run func() error) bool {
	if run == nil {
		return false
	}
	return w.add(name, run)
}

func (w *Workers) add(name string, run func() error) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping {
		return false
	}
	entry := w.entryLocked(name)
	if w.holding {
		entry.State, entry.Reason, entry.run = WorkerPending, heldReason, run
		return true
	}
	w.launchLocked(entry, run)
	return true
}

// Pending records name as a worker that is not running yet, with the reason.
// Adding a worker under that name later replaces the record. A host uses it to
// report a component that is still initializing.
//
// Pending reports false, and records nothing, once the group has begun to
// stop, and while a worker with that name is running or held.
func (w *Workers) Pending(name, reason string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping {
		return false
	}
	if slices.ContainsFunc(w.workers, func(e *worker) bool { return e.Name == name && e.inUse() }) {
		return false
	}
	entry := w.entryLocked(name)
	entry.State, entry.Reason = WorkerPending, reason
	return true
}

// inUse reports whether the worker is running or held, so its entry must stay.
func (e *worker) inUse() bool { return e.State == WorkerRunning || e.run != nil }

// entryLocked returns a new entry for name. It replaces the entries of that
// name that are not in use, so a name that is added again and again keeps one
// entry.
func (w *Workers) entryLocked(name string) *worker {
	w.workers = slices.DeleteFunc(w.workers, func(e *worker) bool {
		return e.Name == name && !e.inUse()
	})
	entry := &worker{Name: name}
	w.workers = append(w.workers, entry)
	return entry
}

// launchLocked starts run and tracks it until it returns.
func (w *Workers) launchLocked(entry *worker, run func() error) {
	if w.active == 0 {
		w.idle = make(chan struct{})
	}
	w.active++
	entry.State, entry.Reason, entry.run = WorkerRunning, "", nil
	entry.StartedAt = time.Now()
	go func() {
		var err error
		// Deferred so that a worker that calls runtime.Goexit is still
		// accounted for.
		defer func() { w.finish(entry, err) }()
		err = recovered(run)
	}()
}

// recovered calls run and turns a panic into a *PanicError.
func recovered(run func() error) (err error) {
	defer func() {
		if value := recover(); value != nil {
			err = &PanicError{Value: value, Stack: debug.Stack()}
		}
	}()
	return run()
}

// finish records how the worker ended.
func (w *Workers) finish(entry *worker, err error) {
	failed := err != nil && !errors.Is(err, context.Canceled)
	if failed {
		// Logged while the worker still counts as running, so Wait does not
		// return before the failure is written.
		w.logFailure(entry.Name, err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	entry.FinishedAt = time.Now()
	switch {
	case failed:
		entry.State, entry.Err = WorkerFailed, err
		if w.failure == nil {
			w.failure = fmt.Errorf("worker %s: %w", entry.Name, err)
			close(w.failed)
		}
	case err == nil && !w.stopping:
		entry.State = WorkerCompleted
	default:
		// The error is kept: it may join a real failure to the cancellation.
		entry.State, entry.Err = WorkerCancelled, err
	}
	w.active--
	if w.active == 0 {
		close(w.idle)
	}
}

func (w *Workers) logFailure(name string, err error) {
	w.mu.Lock()
	logger := w.logger
	w.mu.Unlock()
	if logger == nil {
		logger = slog.Default()
	}
	if panicked, ok := errors.AsType[*PanicError](err); ok {
		logger.Error("worker panicked", "worker", name, "panic", panicked.Value, "stack", string(panicked.Stack))
		return
	}
	logger.Error("worker failed", "worker", name, "error", err)
}

// Failure is closed once a worker has failed. The other workers keep running.
func (w *Workers) Failure() <-chan struct{} { return w.failed }

// Err returns the first failure, with the name of the worker that failed, or
// nil while no worker has failed.
func (w *Workers) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failure
}

// Snapshot returns the state of every worker, sorted by name. It keeps the
// latest entry for each name, so an application that adds workers under a
// fixed set of names gets a snapshot of bounded size. It is safe to call from
// any goroutine.
func (w *Workers) Snapshot() []WorkerSnapshot {
	w.mu.Lock()
	snapshot := make([]WorkerSnapshot, len(w.workers))
	for i, entry := range w.workers {
		snapshot[i] = entry.WorkerSnapshot
	}
	w.mu.Unlock()
	slices.SortStableFunc(snapshot, func(a, b WorkerSnapshot) int { return cmp.Compare(a.Name, b.Name) })
	return snapshot
}

// Attach hands the group to fx. Its start hook starts the held workers in the
// order they were added, after the start hooks registered before Attach. Its
// stop hook is Wait, so every worker is joined before fx stops anything
// registered before Attach.
func (w *Workers) Attach(lc fx.Lifecycle) {
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.holding = false
			for _, entry := range w.workers {
				if entry.run != nil {
					w.launchLocked(entry, entry.run)
				}
			}
			return nil
		},
		OnStop: w.Wait,
	})
}

// Wait refuses new workers and blocks until every running worker has
// returned. Workers that are still pending never run and are recorded as
// cancelled. When ctx ends first it names the workers still running, which are
// the workers Snapshot reports as running.
func (w *Workers) Wait(ctx context.Context) error {
	w.mu.Lock()
	w.stopping = true
	w.holding = false
	now := time.Now()
	for _, entry := range w.workers {
		if entry.State == WorkerPending {
			entry.State, entry.Reason, entry.run = WorkerCancelled, "", nil
			entry.FinishedAt = now
		}
	}
	idle := w.idle
	w.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
	}
	w.mu.Lock()
	var names []string
	for _, entry := range w.workers {
		if entry.State == WorkerRunning {
			names = append(names, entry.Name)
		}
	}
	w.mu.Unlock()
	if len(names) == 0 {
		return nil
	}
	slices.Sort(names)
	names = slices.Compact(names)
	return fmt.Errorf("workers did not stop: %s: %w", strings.Join(names, ", "), context.Cause(ctx))
}
