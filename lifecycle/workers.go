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

// Worker describes a worker for Add.
type Worker struct {
	// Name identifies the worker in Snapshot, in the log, and in the errors
	// of Wait and Err.
	Name string
	// Run is the worker's function. The worker is recorded as failed when Run
	// returns an error that does not wrap context.Canceled, or panics.
	Run func() error
	// Transient drops the worker's record when the worker ends, so Snapshot
	// reports it only while it is pending or running. Set it for a worker
	// whose name is used once, such as a name that carries a request ID.
	// Without it the group keeps one record for each such name for as long as
	// the process runs.
	Transient bool
	// Finished, when set, is called once for a worker Add accepted, with the
	// worker's final record, after Snapshot reports that record or, for a
	// transient worker, no longer reports the worker. It runs on a goroutine
	// the group owns: the worker's, or one Wait starts for a worker the group
	// dropped without running. Wait waits for Finished to return. If the
	// context passed to Wait ends first, Wait returns an error that names the
	// worker. Finished may add workers. A panic in it is recovered and logged
	// with its stack.
	//
	// A failure is written to the log only after Finished returns, so a
	// Finished that does not return keeps that failure out of the log.
	Finished func(WorkerSnapshot)
}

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
	// workers holds the records Snapshot reports. It has one entry for each
	// name, and one more for each further worker that runs under a name while
	// that name is already running. A transient worker's entry is removed
	// when the worker ends.
	workers []*entry
	// live holds the workers the group has a goroutine for and has not
	// released yet. A worker is released after its function has returned,
	// its Finished has been called, and its failure has been logged. A worker
	// dropped without running is live while its Finished is called.
	live    map[*entry]struct{}
	idle    chan struct{} // closed while live is empty
	logger  *slog.Logger
	failed  chan struct{} // closed once a worker has failed
	failure error         // the first failure
}

type entry struct {
	WorkerSnapshot

	// run is the function of a held worker. It is nil in every other worker.
	run       func() error
	transient bool
	finished  func(WorkerSnapshot)
}

// NewWorkers returns a group whose workers start as soon as they are added.
func NewWorkers() *Workers {
	idle := make(chan struct{})
	close(idle)
	return &Workers{live: map[*entry]struct{}{}, idle: idle, failed: make(chan struct{})}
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
	w.holding = true
}

// Go adds a worker. It reports false, without running the worker, once the
// group has begun to stop.
func (w *Workers) Go(name string, run func()) bool {
	if run == nil {
		return false
	}
	return w.Add(Worker{Name: name, Run: func() error {
		run()
		return nil
	}})
}

// GoErr adds a worker whose function reports how it ended. A worker that
// returns an error that does not wrap context.Canceled is recorded as failed.
// Like Go, it reports false, without running the worker, once the group has
// begun to stop.
func (w *Workers) GoErr(name string, run func() error) bool {
	return w.Add(Worker{Name: name, Run: run})
}

// Add adds a worker, like GoErr, with the settings Worker carries: a record
// that is dropped when the worker ends, and a function that is called with
// the final record. It reports false, without running the worker or calling
// Finished, once the group has begun to stop and for a nil Run.
func (w *Workers) Add(worker Worker) bool {
	if worker.Run == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping {
		return false
	}
	added := w.entryLocked(worker.Name)
	added.transient, added.finished = worker.Transient, worker.Finished
	if w.holding {
		added.State, added.Reason, added.run = WorkerPending, heldReason, worker.Run
		return true
	}
	w.launchLocked(added, worker.Run)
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
	if slices.ContainsFunc(w.workers, func(e *entry) bool { return e.Name == name && e.inUse() }) {
		return false
	}
	pending := w.entryLocked(name)
	pending.State, pending.Reason = WorkerPending, reason
	return true
}

// inUse reports whether the worker is running or held, so its entry must stay.
func (e *entry) inUse() bool { return e.State == WorkerRunning || e.run != nil }

// entryLocked returns a new entry for name. It replaces the entries of that
// name that are not in use, so a name that is added again and again keeps one
// entry.
func (w *Workers) entryLocked(name string) *entry {
	w.workers = slices.DeleteFunc(w.workers, func(e *entry) bool {
		return e.Name == name && !e.inUse()
	})
	added := &entry{Name: name}
	w.workers = append(w.workers, added)
	return added
}

// holdLocked makes the worker live, so that Wait does not return before the
// worker is released.
func (w *Workers) holdLocked(e *entry) {
	if len(w.live) == 0 {
		w.idle = make(chan struct{})
	}
	w.live[e] = struct{}{}
}

// launchLocked starts run and tracks it until it is released.
func (w *Workers) launchLocked(e *entry, run func() error) {
	w.holdLocked(e)
	e.State, e.Reason, e.run = WorkerRunning, "", nil
	e.StartedAt = time.Now()
	go func() {
		var err error
		// Deferred so that a worker that panics or calls runtime.Goexit is
		// still accounted for.
		defer func() {
			if value := recover(); value != nil {
				err = &PanicError{Value: value, Stack: debug.Stack()}
			}
			w.finish(e, err)
		}()
		err = run()
	}()
}

// finish records how the worker ended, calls its Finished, logs its failure,
// and releases it, in that order. The record comes first so that neither a
// slow log write nor Finished delays what Snapshot reports.
func (w *Workers) finish(e *entry, err error) {
	failed := err != nil && !errors.Is(err, context.Canceled)
	w.mu.Lock()
	e.FinishedAt = time.Now()
	switch {
	case failed:
		e.State, e.Err = WorkerFailed, err
	case err == nil && !w.stopping:
		e.State = WorkerCompleted
	default:
		// The error is kept: it may join a real failure to the cancellation.
		e.State, e.Err = WorkerCancelled, err
	}
	final := w.finalLocked(e)
	// With nothing to call or log, the worker is released in the same step,
	// so Wait never names a worker that Snapshot reports as ended.
	released := !failed && e.finished == nil
	if released {
		w.releaseLocked(e, nil)
	}
	w.mu.Unlock()
	if released {
		return
	}

	var failure error
	if failed {
		failure = fmt.Errorf("worker %s: %w", e.Name, err)
	}
	// Deferred so that a Finished that calls runtime.Goexit still has the
	// failure logged and the worker released. The worker stays live until
	// then, so Wait does not return before the failure is written.
	defer func() {
		if failed {
			w.logFailure(e.Name, err)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		w.releaseLocked(e, failure)
	}()
	w.notify(e, final)
}

// finalLocked returns the final record of a worker that has ended, and drops
// that record from the group when the worker is transient.
func (w *Workers) finalLocked(e *entry) WorkerSnapshot {
	if e.transient {
		w.workers = slices.DeleteFunc(w.workers, func(other *entry) bool { return other == e })
	}
	return e.WorkerSnapshot
}

// dropLocked finishes a worker that never ran. Its Finished is called on a
// goroutine of its own, and the worker is live until that call returns. Every
// Wait therefore joins the call and names the worker when its context ends
// first, and a Finished that exits its goroutine skips no other worker's.
func (w *Workers) dropLocked(e *entry) {
	final := w.finalLocked(e)
	if e.finished == nil {
		return
	}
	w.holdLocked(e)
	go func() {
		// Deferred so that a Finished that calls runtime.Goexit still
		// releases the worker.
		defer func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.releaseLocked(e, nil)
		}()
		w.notify(e, final)
	}()
}

// releaseLocked ends the group's hold on a live worker and reports its
// failure, if it is the first.
func (w *Workers) releaseLocked(e *entry, failure error) {
	if failure != nil && w.failure == nil {
		w.failure = failure
		close(w.failed)
	}
	delete(w.live, e)
	if len(w.live) == 0 {
		close(w.idle)
	}
}

// notify calls the worker's Finished with its final record. A panic there is
// logged and goes no further, as a worker's own panic does: the record is
// final by then, so the panic cannot become the worker's failure.
func (w *Workers) notify(e *entry, final WorkerSnapshot) {
	if e.finished == nil {
		return
	}
	defer func() {
		if value := recover(); value != nil {
			w.log().Error("worker's Finished panicked",
				"worker", final.Name, "panic", value, "stack", string(debug.Stack()))
		}
	}()
	e.finished(final)
}

func (w *Workers) log() *slog.Logger {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.logger == nil {
		return slog.Default()
	}
	return w.logger
}

func (w *Workers) logFailure(name string, err error) {
	if panicked, ok := errors.AsType[*PanicError](err); ok {
		w.log().Error("worker panicked", "worker", name, "panic", panicked.Value, "stack", string(panicked.Stack))
		return
	}
	w.log().Error("worker failed", "worker", name, "error", err)
}

// Failure is closed once a worker has failed, after its Finished has returned
// and the failure is written to the log. The other workers keep running.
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
// fixed set of names gets a snapshot of bounded size. A transient worker is
// in it only while it is pending or running. It is safe to call from any
// goroutine.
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
			for _, e := range w.workers {
				if e.run != nil {
					w.launchLocked(e, e.run)
				}
			}
			return nil
		},
		OnStop: w.Wait,
	})
}

// Wait refuses new workers and blocks until every running worker has
// returned, its Finished has been called, and its failure is written to the
// log. Workers that are still pending never run and are recorded as
// cancelled, and Wait blocks until their Finished has been called too. When
// ctx ends first it names the workers that have not ended: the workers
// Snapshot reports as running, and a worker whose Finished or the write of
// its failure to the log has not returned.
func (w *Workers) Wait(ctx context.Context) error {
	w.mu.Lock()
	w.stopping = true
	now := time.Now()
	// Collected first, because dropping a transient worker changes w.workers.
	var dropped []*entry
	for _, e := range w.workers {
		if e.State == WorkerPending {
			e.State, e.Reason, e.run = WorkerCancelled, "", nil
			e.FinishedAt = now
			dropped = append(dropped, e)
		}
	}
	for _, e := range dropped {
		w.dropLocked(e)
	}
	idle := w.idle
	w.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
	}
	w.mu.Lock()
	names := make([]string, 0, len(w.live))
	for e := range w.live {
		names = append(names, e.Name)
	}
	w.mu.Unlock()
	if len(names) == 0 {
		return nil
	}
	slices.Sort(names)
	names = slices.Compact(names)
	return fmt.Errorf("workers did not stop: %s: %w", strings.Join(names, ", "), context.Cause(ctx))
}
