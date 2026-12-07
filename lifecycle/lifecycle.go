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
// component calls fx.Shutdowner.Shutdown:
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
// When Wait runs out of time it names the workers still running, and those
// are the workers Snapshot reports as running.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	shutdown    *latch
	stopTimeout time.Duration
	// running holds one token while hooks run, so no stop hook runs beside a
	// start hook. It is a channel because a goroutine waiting on a channel is
	// durably blocked under testing/synctest and one waiting on a mutex is
	// not, and the tests need to see a Stop that waits for a start hook.
	running chan struct{}
	// stopping is set as soon as Stop is called, before Stop waits for a
	// start hook that is running, so that no later start hook runs.
	stopping *latch
	// unfinished is the error of a Stop whose deadline passed after it had
	// run a hook. Every later Stop wraps it. running guards it.
	unfinished error
	// result is what the stop hooks reported in the Stop that ran the last
	// of them in time. A later Stop returns it. running guards it.
	result error
}

// New builds the application from opts. When a constructor or invoked
// function fails, New runs the stop hooks registered so far, newest first, and
// returns the failure without fx's dependency-path wrapping. ctx supplies the
// values for that unwinding; its cancellation does not cut the unwinding
// short, the fx stop timeout does.
//
// Components register hooks through fx.Lifecycle and request shutdown through
// fx.Shutdowner. logger receives fx's build events at debug level; nil
// discards them.
func New(ctx context.Context, logger *slog.Logger, opts ...fx.Option) (*App, error) {
	a := &App{
		hooks:    &hooks{},
		shutdown: newLatch(),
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
		return nil, withUnwind(dig.RootCause(err), a.unwind(ctx))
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
// A Start called after Stop returns that error too.
func (a *App) Start(ctx context.Context) error {
	err := a.start(ctx)
	if err == nil {
		return nil
	}
	return withUnwind(err, a.unwind(ctx))
}

// errShutdownRequested ends a start that a component asked to stop.
var errShutdownRequested = errors.New("lifecycle: shutdown requested during startup")

// errStopCalled ends a start that Stop interrupted or came before.
var errStopCalled = errors.New("lifecycle: Stop was called before Start returned")

func (a *App) start(ctx context.Context) error {
	a.running <- struct{}{}
	defer func() { <-a.running }()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Checked after the last hook too. The Stop may have run out of time
		// while it waited for that hook, and then only this start can release
		// what the hooks started.
		if a.stopping.isSet() {
			return errStopCalled
		}
		start, ok := a.hooks.nextStart()
		if !ok {
			return nil
		}
		// Only a hook that has yet to start is refused. Once every hook has
		// started, a stop request is an ordinary shutdown.
		if a.shutdown.isSet() {
			return errShutdownRequested
		}
		if err := start(ctx); err != nil {
			return err
		}
	}
}

// withUnwind adds what the unwinding reported to the failure that caused it.
// A clean unwinding leaves the failure as its own error value.
func withUnwind(err, unwindErr error) error {
	if unwindErr == nil {
		return err
	}
	return errors.Join(err, unwindErr)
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
		return fmt.Errorf("lifecycle: no stop hook ran, because an earlier Stop ran out of time: %w", a.unfinished)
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
		errs = append(errs, fmt.Errorf("lifecycle: %d stop hooks did not run: %w", skipped, context.Cause(ctx)))
	}
	err := errors.Join(errs...)
	if ranHook && err != nil {
		a.unfinished = err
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
// A stop asked for before startup finishes cancels the context of the start
// hook that is running. It is a clean exit, whatever that hook returns: Run
// then returns only what the stop hooks reported.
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
	err := a.start(startCtx)
	// A stop asked for during the start is read from the request itself. The
	// hook that was running returns its own error, and the goroutine above
	// may not have canceled startCtx yet when that hook asked for shutdown.
	stoppedEarly := startCtx.Err() != nil || a.shutdown.isSet() || a.stopping.isSet()
	cancelStart()
	if err != nil {
		unwindErr := a.unwind(ctx)
		if stoppedEarly {
			return unwindErr
		}
		return withUnwind(err, unwindErr)
	}

	select {
	case <-ctx.Done():
	case <-a.Done():
	case <-a.stopping.done:
	}
	return a.unwind(ctx)
}

// unwind stops the application within the fx stop timeout. It keeps ctx's
// values without the cancellation that began the shutdown, which the bounded
// stop must outlive.
func (a *App) unwind(ctx context.Context) error {
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.stopTimeout)
	defer cancel()
	return a.Stop(stopCtx)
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

// shutdowner is the fx.Shutdowner the components see.
type shutdowner struct{ requested *latch }

func (s shutdowner) Shutdown(...fx.ShutdownOption) error {
	s.requested.set()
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
// running, as the same error value the function returned.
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
	stopErr := app.unwind(ctx)
	if runErr == nil {
		return stopErr
	}
	return withUnwind(runErr, stopErr)
}
