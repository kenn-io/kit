// Package lifecycle runs the start and stop hooks of an fx application for a
// process that holds a database, a file lock, listeners, or other resources
// it must release on every exit path.
//
// fx builds the dependency graph. App runs the hooks the components register.
// New replaces fx.Lifecycle and fx.Shutdowner in the graph, so components
// register hooks and request shutdown the way any fx component does, and fx's
// own Start, Stop and Run are never called.
//
// # Guarantees
//
// App gives guarantees that fx's own hook runner does not:
//
//   - A constructor that fails after earlier constructors acquired resources
//     still has those resources released. fx stops nothing, because no hook
//     has started.
//   - A failed or canceled start stops every registered hook. fx stops only
//     the hooks before the failed one, and none when the start was canceled.
//   - Start and Stop return only when no hook is running. fx returns when its
//     context ends and leaves the hook it was running on another goroutine.
//   - A stop has one deadline. A hook still running at the deadline is waited
//     for, and the hooks after it do not run, because they would close what
//     the unfinished hook may still be using. That stop is final, so a later
//     Stop runs nothing either.
//   - A stop that ended with hooks unfinished says so. Its error matches
//     ErrStopUnfinished, and so does the error of the New, Start, Run or
//     OneShot that ran the stop. A stop whose hooks all ran in time does not
//     match it, even when they reported failures.
//   - Nothing installs a signal handler. Waiting on fx for shutdown installs
//     one, which swallows the second interrupt a program may use to force an
//     exit. The caller handles signals and cancels the context it passes to
//     Run.
//
// Hooks run one at a time on the goroutine that calls Start, Stop or Run. A
// hook that ignores its context blocks that call until the hook returns. A
// Stop called while a start hook runs waits for that hook, and no later start
// hook runs.
//
// The context passed to Start or Run is the only limit on a start, and
// fx.StartTimeout has no effect. fx.StopTimeout, 15 seconds unless set,
// limits the stop that New, Start, Run and OneShot run after a failure or at
// shutdown. Stop is limited by the context it is given.
//
// # An application built inside a start hook
//
// A start hook may build and start a second application: a daemon answers
// probes first, for example, and builds its backend afterwards. Pass New and
// Start the context the hook received, or one derived from it, and stop the
// inner application from a stop hook of the outer one:
//
//	var backend *lifecycle.App
//	lc.Append(fx.Hook{
//		OnStart: func(ctx context.Context) error {
//			app, err := lifecycle.New(ctx, logger, backendModule)
//			if err != nil {
//				return err
//			}
//			if err := app.Start(ctx); err != nil {
//				return err
//			}
//			backend = app
//			return nil
//		},
//		OnStop: func(ctx context.Context) error {
//			if backend == nil {
//				return nil
//			}
//			return backend.Stop(ctx)
//		},
//	})
//
// The outer application then covers the inner one in two ways:
//
//   - One stop timeout covers both. The inner application unwinds a failed
//     build or start within the outer application's stop timeout, and the
//     time that takes is taken from the outer application's own unwinding
//     when the hook returns an error. A hook that returns no error gives the
//     time back. When a hook builds several inner applications at once, they
//     share that timeout, and time that their unwindings take together
//     counts once.
//   - The outer application releases nothing under unfinished inner work.
//     When the hook returns an error that matches ErrStopUnfinished, the
//     outer application runs none of its stop hooks, then or later, because
//     they would release what the unfinished inner hook may still be using.
//     Start and Run return that error, also when a stop was asked for during
//     the start.
//
// Once the inner application has started, a shutdown that one of its
// components requests stops neither application here, because nothing waits
// on the inner application's Done. A host that wants such a request to stop
// both starts a worker that waits on backend.Done() and on its own context,
// and requests shutdown of the outer application through fx.Shutdowner when
// Done is closed. A request made while inner start hooks are still to run
// fails the inner Start, and with it the outer hook.
//
// # A failure whose unwinding also failed
//
// New, Start, Run and OneShot stop the application after a failure. When that
// stop reports nothing, they return the failure as its own error value. When
// a stop hook fails or the stop runs out of time, they return an *UnwindError
// that holds the two apart:
//
//	app, err := lifecycle.New(ctx, logger, opts...)
//	if unwound, ok := errors.AsType[*lifecycle.UnwindError](err); ok {
//		// unwound.Cause is the constructor's failure.
//		// unwound.Unwind is what the stop hooks reported.
//	}
//
// A caller that treats one kind of failure as a clean exit, such as a
// constructor canceled by a signal, checks that no UnwindError came with it.
// errors.Is and errors.As on the returned error reach both parts.
//
// # What the application must do
//
// The guarantees hold for an application built this way:
//
//   - Constructors acquire resources and start nothing. A constructor opens
//     the store, takes the lock, or binds the listener. It starts no
//     goroutine and serves no request, so a failed build has only resources
//     to release.
//   - Each release is registered next to its acquisition. The constructor
//     that acquires a resource appends the stop hook that releases it before
//     returning, so the resource is released whichever later step fails.
//   - Readiness is the first start hook. The hook that makes the process
//     reachable, for example by serving its listeners, is registered before
//     every other start hook, so a process that fails to become ready has
//     started nothing else.
//   - Slow work runs in Workers after readiness. Start hooks run one after
//     another, so a slow hook delays every hook after it. Hold the Workers
//     while the graph is built, call Attach after registering the readiness
//     hook, and after Attach register the stop hook that cancels the workers'
//     context.
//
// Components that follow these rules:
//
//	func openStore(lc fx.Lifecycle) (*Store, error) {
//		store, err := Open()
//		if err != nil {
//			return nil, err
//		}
//		lc.Append(fx.StopHook(store.Close))
//		return store, nil
//	}
//
//	func newWorkers() *lifecycle.Workers {
//		workers := lifecycle.NewWorkers()
//		workers.Hold()
//		return workers
//	}
//
//	func serve(lc fx.Lifecycle, srv *Server, workers *lifecycle.Workers, cancel context.CancelFunc) {
//		lc.Append(fx.StartHook(srv.Serve))
//		workers.Attach(lc)
//		lc.Append(fx.StopHook(func(ctx context.Context) error {
//			cancel()
//			return srv.Shutdown(ctx)
//		}))
//	}
//
// At shutdown the last hook runs first. It cancels the context the workers
// were built with and stops the server. The hook Attach registered then joins
// the workers, and the store closes after every worker has returned.
//
// The process builds the graph and runs it until its context ends or a
// component calls fx.Shutdowner.Shutdown (passing a non-zero fx.ExitCode causes
// Run to return an *ExitError, or an *UnwindError wrapping it when stopping
// also fails):
//
//	app, err := lifecycle.New(ctx, logger,
//		fx.Provide(openStore, newServer, newWorkers),
//		fx.Invoke(serve),
//	)
//	if err != nil {
//		return err
//	}
//	return app.Run(ctx)
//
// OneShot runs one function against a graph, for a command that starts, does
// its work and exits. Workers also works without fx. A caller that never
// calls Hold or Attach adds workers with Go and joins them with Wait.
//
// # Worker status
//
// Workers records what became of each worker, and Snapshot returns a copy of
// those records for a health or status endpoint: the name, the state, the
// start and finish times, and the failure. A worker is pending, running,
// completed, failed or cancelled.
//
//   - Pending records a name that is not running yet, with a reason a person
//     can read. A component that is still initializing is reported this way
//     while the process stays ready, and adding the worker later replaces the
//     record. A worker added while the group holds its workers is pending too.
//   - A worker added with GoErr that returns an error is failed. A worker that
//     panics is failed with a *PanicError, and the panic and its stack are
//     logged. The process does not crash.
//   - A worker that returns an error wrapping context.Canceled, or returns no
//     error after the group began to stop, is cancelled, and the snapshot
//     keeps the error it returned. A worker that was still pending when the
//     group began to stop is cancelled too.
//
// Go and GoErr keep the record of a worker after it ends, and adding the name
// again replaces it. That suits a fixed set of names. Add takes a Worker,
// which has two more settings:
//
//   - Transient drops the record when the worker ends. A host that names a
//     worker after one request sets it, so the records do not grow with the
//     number of requests. The worker is still joined and named by Wait, and
//     its failure is still logged under its name.
//   - Finished is called with the worker's final record. By then Snapshot
//     reports that record, except for a transient worker, which Snapshot no
//     longer lists. A host that wakes its own waiters there therefore passes
//     them the record. Waking them from a defer in the worker's function is
//     too early: the function has not returned, so the record still says
//     running.
//
// The record is set before the failure is logged, so a slow log write delays
// neither Snapshot nor Finished. Wait still returns only after Finished has
// returned and the failure is written, and Failure is closed after both.
//
// Workers records a failure and leaves the other workers running. What the
// failure means is the application's decision. An application that only
// reports it reads Snapshot. An application that stops on it waits on Failure
// and returns Err:
//
//	select {
//	case <-ctx.Done():
//	case <-workers.Failure():
//		return workers.Err()
//	}
//
// When Wait runs out of time it names the workers that have not ended: the
// workers Snapshot reports as running, and a worker whose Finished call or
// the write of its failure to the log has not returned.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"sync"
	"time"

	"go.uber.org/dig"
	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"
)

// App is an fx application whose stop hooks run on every exit path.
type App struct {
	hooks *hooks
	// shutdown is set once a component has requested shutdown.
	shutdown    *shutdownSignal
	stopTimeout time.Duration
	// running holds one token while hooks run, so no stop hook runs beside a
	// start hook. It is a channel because a goroutine waiting on a channel is
	// durably blocked under testing/synctest and one waiting on a mutex is
	// not, and the tests need to see a Stop that waits for a start hook.
	running chan struct{}
	// stopping is set as soon as Stop is called, before Stop waits for a
	// start hook that is running, so that no later start hook runs.
	stopping *latch
	// unfinished is set once a Stop's deadline passed after it had run a
	// hook, or a start hook left a stop of its own unfinished. It wraps that
	// error and says which of the two happened. Every later Stop returns it.
	// running guards it.
	unfinished error
	// result is what the stop hooks reported in the Stop that ran the last
	// of them in time. A later Stop returns it. running guards it.
	result error
}

// New builds the application from opts. When a constructor or invoked
// function fails, New runs the stop hooks registered so far, newest first, and
// returns the failure without fx's dependency-path wrapping. ctx supplies the
// values for that unwinding; its cancellation does not cut the unwinding
// short, the fx stop timeout does. When the unwinding reports an error too,
// New returns an *UnwindError, and that error matches ErrStopUnfinished when
// the unwinding ran out of time.
//
// When ctx comes from a start hook of another application, the unwinding also
// ends within that application's stop timeout, and the time it takes is taken
// from that application's own unwinding.
//
// Components register hooks through fx.Lifecycle and request shutdown through
// fx.Shutdowner. logger receives fx's build events at debug level; nil
// discards them.
func New(ctx context.Context, logger *slog.Logger, opts ...fx.Option) (*App, error) {
	a := &App{
		hooks:    &hooks{},
		shutdown: newShutdownSignal(),
		stopping: newLatch(),
		running:  make(chan struct{}, 1),
	}
	app := fx.New(
		fx.WithLogger(func() fxevent.Logger { return eventLogger(logger) }),
		fx.Decorate(func(fx.Lifecycle) fx.Lifecycle { return a.hooks }),
		fx.Decorate(func(fx.Shutdowner) fx.Shutdowner { return shutdowner{a.shutdown} }),
		fx.Options(opts...),
	)
	a.stopTimeout = app.StopTimeout()
	if err := app.Err(); err != nil {
		return nil, withUnwind(dig.RootCause(err), a.unwind(ctx, budgetFrom(ctx)))
	}
	return a, nil
}

func eventLogger(logger *slog.Logger) fxevent.Logger {
	if logger == nil {
		return fxevent.NopLogger
	}
	events := &fxevent.SlogLogger{Logger: logger}
	// New returns every failure to the caller, which reports it once.
	events.UseLogLevel(slog.LevelDebug)
	events.UseErrorLevel(slog.LevelDebug)
	return events
}

// Start runs the start hooks in registration order. When a hook fails, ctx
// ends first, or Stop is called before Start returns, Start runs no further
// start hook and runs every registered stop hook before it returns an error.
// A Start called after Stop returns that error too. When the stop hooks
// report an error as well, Start returns an *UnwindError.
//
// A start hook whose error matches ErrStopUnfinished has left a stop of its
// own unfinished. Start then runs no stop hook, because the hooks would
// release what that unfinished work may still be using, and returns an error
// that wraps the hook's. The state is final, as after a Stop that ran out of
// time.
func (a *App) Start(ctx context.Context) error {
	budget, err := a.start(ctx)
	if err == nil {
		return nil
	}
	return afterStart(err, a.unwind(ctx, budget))
}

// afterStart is the error of a start that failed with err and was unwound.
func afterStart(err, unwindErr error) error {
	if errors.Is(err, ErrStopUnfinished) {
		// The start made the application final, so the unwinding ran no hook
		// and its error wraps err.
		return unwindErr
	}
	return withUnwind(err, unwindErr)
}

// ErrStopUnfinished reports that a stop ended before every stop hook had run
// and returned in time. What the remaining hooks release is still held, and
// what they stop may still be running.
var ErrStopUnfinished = errors.New("lifecycle: the stop ended before every stop hook had finished")

// errShutdownRequested ends a start that a component asked to stop.
var errShutdownRequested = errors.New("lifecycle: shutdown requested during startup")

// errStopCalled ends a start that Stop interrupted or came before.
var errStopCalled = errors.New("lifecycle: Stop was called before Start returned")

// start runs the start hooks. It returns the budget the unwinding of a failed
// start has to stay within: the failed hook's, less what the hook spent
// unwinding applications of its own.
func (a *App) start(ctx context.Context) (*stopBudget, error) {
	a.running <- struct{}{}
	defer func() { <-a.running }()
	outer := budgetFrom(ctx)
	for {
		if err := ctx.Err(); err != nil {
			return outer, err
		}
		// Checked after the last hook too. The Stop may have run out of time
		// while it waited for that hook, and then only this start can release
		// what the hooks started.
		if a.stopping.isSet() {
			return outer, errStopCalled
		}
		// A hook of another Start left a stop unfinished, and this Start got
		// here before the Stop that follows. The application is final, so
		// nothing could stop what a hook started now.
		if a.unfinished != nil {
			return outer, a.unfinished
		}
		start, ok := a.hooks.nextStart()
		if !ok {
			return outer, nil
		}
		// Only a hook that has yet to start is refused. Once every hook has
		// started, a stop request is an ordinary shutdown.
		if a.shutdown.isSet() {
			return outer, errShutdownRequested
		}
		budget := newStopBudget(a.stopTimeout, outer)
		if err := start(context.WithValue(ctx, stopBudgetKey{}, budget)); err != nil {
			if errors.Is(err, ErrStopUnfinished) {
				// What the hook left unfinished may be using what the stop
				// hooks release, so none of them may run.
				a.unfinished = fmt.Errorf("lifecycle: no stop hook ran, because a start hook left a stop unfinished: %w", err)
			}
			return budget, err
		}
		budget.release()
	}
}

// ExitError reports that a component requested shutdown through fx.Shutdowner
// with a non-zero fx.ExitCode. Run returns it after stopping the application,
// or wraps it as the Cause of an *UnwindError when stopping also fails.
type ExitError struct {
	Code int
}

// Error returns a message naming the requested exit code.
func (e *ExitError) Error() string {
	return fmt.Sprintf("lifecycle: shutdown requested with exit code %d", e.Code)
}

// UnwindError is a failure whose unwinding failed too. New, Start, Run and
// OneShot return one when the stop they run after a failure reports an error
// or runs out of time. They return the failure as its own error value when
// that stop reports nothing, so an UnwindError always has both parts.
//
// errors.AsType finds it, and errors.Is and errors.As reach both parts through
// it.
//
// Cause may itself contain an UnwindError, when a constructor built and
// stopped an application of its own. errors.AsType finds that inner one when
// the outer stop reported nothing. It also means a release failed.
type UnwindError struct {
	// Cause is the failure that began the unwinding: what a constructor, an
	// invoked function, a start hook, or OneShot's function returned, or the
	// reason a start was canceled.
	Cause error
	// Unwind is what the stop reported: the errors of the stop hooks that
	// failed, and how many did not run when the stop ran out of time.
	Unwind error
}

// Error returns both messages, the cause first, on separate lines.
func (e *UnwindError) Error() string { return e.Cause.Error() + "\n" + e.Unwind.Error() }

// Unwrap returns the cause and the unwinding's error.
func (e *UnwindError) Unwrap() []error { return []error{e.Cause, e.Unwind} }

// withUnwind adds what the unwinding reported to the failure that caused it.
// A clean unwinding leaves the failure as its own error value.
func withUnwind(err, unwindErr error) error {
	if unwindErr == nil {
		return err
	}
	return &UnwindError{Cause: err, Unwind: unwindErr}
}

// Stop runs the stop hooks newest first, each at most once, until ctx ends.
// It waits for a hook that is still running when ctx ends. The hooks after it
// do not run, because they would close what the unfinished hook may still be
// using; the error says how many.
//
// A Stop that ran a hook, ran out of time, and returns an error is final,
// with or without hooks left to run. Every later call runs nothing and
// returns an error that wraps the first one, so a retry can neither close
// what the unfinished hook is using nor report success. A call whose ctx
// ended before it ran any hook has left nothing unfinished, and a later call
// runs the hooks.
//
// The error of a Stop that ran out of time matches ErrStopUnfinished, whether
// the Stop is final or ran no hook. A Stop whose hooks all ran in time
// returns what they reported, which does not match it.
//
// A call that finds no stop hook left to run returns what the hooks reported
// when they ran. Every caller therefore learns how the stop went, whichever
// call ran the hooks.
//
// No start hook begins once Stop has been called. When a start hook is
// running, Stop waits for it to return before it runs the stop hooks, and the
// Start that was running it returns an error.
func (a *App) Stop(ctx context.Context) error {
	a.stopping.set()
	a.running <- struct{}{}
	defer func() { <-a.running }()
	if a.unfinished != nil {
		return a.unfinished
	}
	var errs []error
	for ctx.Err() == nil {
		stop, ok := a.hooks.nextStop()
		if !ok {
			if len(errs) > 0 {
				a.result = errors.Join(errs...)
			}
			return a.result
		}
		errs = append(errs, stop(ctx))
	}
	ranHook := len(errs) > 0
	skipped := a.hooks.pendingStops()
	if !ranHook && skipped == 0 {
		// ctx had ended, and no hook was left to run.
		return a.result
	}
	// The deadline passed. A stop that had run a hook by then and reports an
	// error may have left that hook unfinished, whether or not hooks were
	// left after it, so it is final.
	if skipped > 0 {
		errs = append(errs, fmt.Errorf("%d of the stop hooks did not run: %w", skipped, context.Cause(ctx)))
	}
	err := errors.Join(errs...)
	if err == nil {
		return nil
	}
	err = fmt.Errorf("%w: %w", ErrStopUnfinished, err)
	if ranHook {
		a.unfinished = fmt.Errorf("lifecycle: no stop hook ran, because an earlier Stop ran out of time: %w", err)
	}
	return err
}

// Done is closed once a component has requested shutdown.
func (a *App) Done() <-chan struct{} { return a.shutdown.done }

// Run starts the application, waits until a stop is asked for, and stops the
// application within the fx stop timeout. A stop is asked for when ctx ends, a
// component requests shutdown, or Stop is called. Run returns what the stop
// hooks reported, also when another caller's Stop ran them.
//
// When a component requested shutdown with a non-zero fx.ExitCode, Run returns
// an *ExitError with that code, or an *UnwindError with that *ExitError as
// Cause when the stop hooks report an error too.
//
// A stop asked for before startup finishes cancels the context of the start
// hook that is running. It is a clean exit, whatever that hook returns: Run
// then returns only what the stop hooks reported (plus any non-zero
// fx.ExitCode).
//
// The exception is a start hook whose error matches ErrStopUnfinished. As in
// Start, Run then runs no stop hook and returns an error that wraps the
// hook's, whether or not a stop was asked for.
//
// When a start hook fails with no stop asked for, Run returns that failure,
// or an *UnwindError when the stop hooks report an error too.
func (a *App) Run(ctx context.Context) error {
	startCtx, cancelStart := context.WithCancel(ctx)
	// A start hook may wait for its context, so a stop asked for by a
	// component or through Stop has to cancel the start.
	go func() {
		select {
		case <-a.Done():
			cancelStart()
		case <-a.stopping.done:
			cancelStart()
		case <-startCtx.Done():
		}
	}()
	budget, err := a.start(startCtx)
	// A stop asked for during the start is read from the request itself. The
	// hook that was running returns its own error, and the goroutine above
	// may not have canceled startCtx yet when that hook asked for shutdown.
	stoppedEarly := startCtx.Err() != nil || a.shutdown.isSet() || a.stopping.isSet()
	cancelStart()
	if err != nil {
		exitCode := a.shutdown.code()
		unwindErr := a.unwind(ctx, budget)
		if errors.Is(err, ErrStopUnfinished) {
			return withExitCode(exitCode, unwindErr)
		}
		if stoppedEarly {
			return withExitCode(exitCode, unwindErr)
		}
		return afterStart(err, unwindErr)
	}

	select {
	case <-ctx.Done():
	case <-a.Done():
	case <-a.stopping.done:
	}
	exitCode := a.shutdown.code()
	return withExitCode(exitCode, a.unwind(ctx, budget))
}

func withExitCode(code int, unwindErr error) error {
	if code == 0 {
		return unwindErr
	}
	return withUnwind(&ExitError{Code: code}, unwindErr)
}

// unwind stops the application within the fx stop timeout and within what
// budget has left, and takes the time the stop took from budget. It keeps
// ctx's values without the cancellation that began the shutdown, which the
// bounded stop must outlive.
func (a *App) unwind(ctx context.Context, budget *stopBudget) error {
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget.begin(a.stopTimeout))
	defer cancel()
	defer budget.end()
	return a.Stop(stopCtx)
}

// stopBudget is the time left for the stops that follow from one start hook.
// The hook's context carries it. An application built or started under that
// context unwinds within the budget and takes the time from it, so that
// application and the one that ran the hook share one stop timeout. A nil
// budget sets no limit.
type stopBudget struct {
	// parent is the budget of the start hook that the application running
	// this hook was itself started under.
	parent *stopBudget
	// mu guards the fields below. A hook may unwind applications on several
	// goroutines.
	mu sync.Mutex
	// left is the time left when no unwinding is running.
	left time.Duration
	// running counts the unwindings in progress, and since is when the first
	// of them began. The time they take is taken from left when the last of
	// them ends, so time that several take together counts once.
	running int
	since   time.Time
}

type stopBudgetKey struct{}

func newStopBudget(timeout time.Duration, parent *stopBudget) *stopBudget {
	return &stopBudget{parent: parent, left: timeout}
}

// budgetFrom returns the budget of the start hook ctx comes from, or nil.
func budgetFrom(ctx context.Context) *stopBudget {
	b, _ := ctx.Value(stopBudgetKey{}).(*stopBudget)
	return b
}

// begin records that an unwinding begins and returns timeout, cut to what b
// and the budgets above it have left at this moment. end must follow.
func (b *stopBudget) begin(timeout time.Duration) time.Duration {
	for ; b != nil; b = b.parent {
		b.mu.Lock()
		now := time.Now()
		if b.running == 0 {
			b.since = now
		}
		b.running++
		timeout = min(timeout, b.left-now.Sub(b.since))
		b.mu.Unlock()
	}
	return timeout
}

// end records that an unwinding ended, in b and in the budgets above it.
func (b *stopBudget) end() {
	for ; b != nil; b = b.parent {
		b.mu.Lock()
		b.running--
		if b.running == 0 {
			b.left -= time.Since(b.since)
		}
		b.mu.Unlock()
	}
}

// release ends the limit b sets. The hook returned no error, so no stop
// follows from it, and a context that outlives the hook may still carry b.
func (b *stopBudget) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.left = math.MaxInt64
}

// latch is a signal that is set once and stays set. It can be read and
// waited for.
type latch struct {
	once sync.Once
	done chan struct{}
}

func newLatch() *latch { return &latch{done: make(chan struct{})} }

func (l *latch) set() { l.once.Do(func() { close(l.done) }) }

func (l *latch) isSet() bool {
	select {
	case <-l.done:
		return true
	default:
		return false
	}
}

// shutdownSignal is a latch that also carries the exit code of the first
// shutdown request. exitCode is written inside once.Do before done is closed,
// so reading exitCode after observing done closed is race-free.
type shutdownSignal struct {
	once     sync.Once
	done     chan struct{}
	exitCode int
}

func newShutdownSignal() *shutdownSignal {
	return &shutdownSignal{done: make(chan struct{})}
}

func (s *shutdownSignal) set(code int) {
	s.once.Do(func() {
		s.exitCode = code
		close(s.done)
	})
}

func (s *shutdownSignal) isSet() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *shutdownSignal) code() int {
	if !s.isSet() {
		return 0
	}
	return s.exitCode
}

var exitCodeOptionType = reflect.TypeOf(fx.ExitCode(0))

func shutdownExitCode(opts []fx.ShutdownOption) int {
	code := 0
	for _, opt := range opts {
		if opt == nil || exitCodeOptionType == nil {
			continue
		}
		val := reflect.ValueOf(opt)
		if val.Type() == exitCodeOptionType && val.CanInt() {
			code = int(val.Int())
		}
	}
	return code
}

// shutdowner is the fx.Shutdowner the components see.
type shutdowner struct{ requested *shutdownSignal }

func (s shutdowner) Shutdown(opts ...fx.ShutdownOption) error {
	s.requested.set(shutdownExitCode(opts))
	return nil
}

// hooks is the fx.Lifecycle the components see. It only records; App runs
// what it holds.
type hooks struct {
	mu     sync.Mutex
	starts []func(context.Context) error
	stops  []func(context.Context) error
}

func (h *hooks) Append(hook fx.Hook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if hook.OnStart != nil {
		h.starts = append(h.starts, hook.OnStart)
	}
	if hook.OnStop != nil {
		h.stops = append(h.stops, hook.OnStop)
	}
}

// nextStart removes and returns the oldest start hook that has not run.
func (h *hooks) nextStart() (func(context.Context) error, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.starts) == 0 {
		return nil, false
	}
	start := h.starts[0]
	// Delete clears the slot it frees, so what the hook captured for startup
	// is not kept for the life of the process.
	h.starts = slices.Delete(h.starts, 0, 1)
	return start, true
}

// nextStop removes and returns the newest stop hook that has not run.
func (h *hooks) nextStop() (func(context.Context) error, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	last := len(h.stops) - 1
	if last < 0 {
		return nil, false
	}
	stop := h.stops[last]
	h.stops = h.stops[:last]
	return stop, true
}

func (h *hooks) pendingStops() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.stops)
}

// OneShot builds the graph from opts, starts it, calls fn with params filled
// from the graph, and stops the graph. P is a type the graph provides or a
// struct embedding fx.In. fx builds only what P needs, so a command that asks
// for no daemon connection never dials one.
//
// OneShot returns fn's error, or the constructor failure that kept fn from
// running, as the same error value the function returned. When stopping the
// graph after that failure reports an error too, OneShot returns an
// *UnwindError.
func OneShot[P any](ctx context.Context, fn func(context.Context, P) error, opts ...fx.Option) error {
	var params P
	app, err := New(ctx, nil, fx.Options(opts...), fx.Populate(&params))
	if err != nil {
		return err
	}
	if err := app.Start(ctx); err != nil {
		return err
	}
	runErr := fn(ctx, params)
	stopErr := app.unwind(ctx, budgetFrom(ctx))
	if runErr == nil {
		return stopErr
	}
	return withUnwind(runErr, stopErr)
}
