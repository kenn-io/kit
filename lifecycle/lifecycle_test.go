package lifecycle_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"go.kenn.io/kit/lifecycle"
)

type (
	first  struct{}
	second struct{}
	third  struct{}
)

// stopLog records the order stop hooks ran in.
type stopLog []string

func (l *stopLog) hook(name string) fx.Hook {
	return fx.Hook{OnStop: func(context.Context) error {
		*l = append(*l, name)
		return nil
	}}
}

func TestNewStopsBuiltComponentsWhenLaterConstructorFails(t *testing.T) {
	var stopped stopLog
	boom := errors.New("open store: disk full")

	app, err := lifecycle.New(t.Context(), nil,
		fx.Provide(
			func(lc fx.Lifecycle) *first {
				lc.Append(stopped.hook("first"))
				return &first{}
			},
			func(lc fx.Lifecycle, _ *first) *second {
				lc.Append(stopped.hook("second"))
				return &second{}
			},
			func(*second) (*third, error) { return nil, boom },
		),
		fx.Invoke(func(*third) {}),
	)

	require.Nil(t, app)
	require.Same(t, boom, err, "the failure must be the constructor.s own error, without fx.s dependency path")
	require.Equal(t, stopLog{"second", "first"}, stopped)
}

func TestStartFailureStopsEveryRegisteredHook(t *testing.T) {
	for _, tt := range []struct {
		name   string
		cancel bool
	}{
		{name: "failed_hook"},
		// fx rolls back under the start context, so a canceled start would
		// otherwise stop nothing.
		{name: "canceled_start", cancel: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stopped stopLog
			boom := errors.New("publish readiness: read-only directory")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			app, err := lifecycle.New(ctx, nil, fx.Invoke(func(lc fx.Lifecycle) {
				lc.Append(stopped.hook("before"))
				lc.Append(fx.Hook{OnStart: func(context.Context) error {
					if tt.cancel {
						cancel()
						return nil
					}
					return boom
				}})
				// fx's own rollback never reaches hooks registered after the
				// one that failed.
				lc.Append(stopped.hook("after"))
			}))
			require.NoError(t, err)

			err = app.Start(ctx)

			if tt.cancel {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorIs(t, err, boom)
			}
			require.Equal(t, stopLog{"after", "before"}, stopped)
		})
	}
}

func TestRunStopsInReverseOrderWhenContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopped stopLog
		ctx, cancel := context.WithCancel(t.Context())
		app, err := lifecycle.New(ctx, nil, fx.Invoke(func(lc fx.Lifecycle) {
			lc.Append(stopped.hook("store"))
			lc.Append(stopped.hook("server"))
		}))
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() { done <- app.Run(ctx) }()
		synctest.Wait()
		require.Empty(t, stopped, "Run must keep the application up until ctx ends")

		cancel()
		require.NoError(t, <-done)
		require.Equal(t, stopLog{"server", "store"}, stopped)
	})
}

func TestRunStopsWhenComponentRequestsShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopped stopLog
		var shutdown fx.Shutdowner
		app, err := lifecycle.New(t.Context(), nil,
			fx.Populate(&shutdown),
			fx.Invoke(func(lc fx.Lifecycle) { lc.Append(stopped.hook("server")) }),
		)
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() { done <- app.Run(t.Context()) }()
		synctest.Wait()
		require.Empty(t, stopped)

		require.NoError(t, shutdown.Shutdown())
		require.NoError(t, <-done)
		require.Equal(t, stopLog{"server"}, stopped)
	})
}

// A component can ask for shutdown from a start hook. The hooks after it must
// not start, because one of them may launch every worker, and Run reports a
// clean exit.
func TestRunTreatsShutdownBeforeStartupFinishesAsCleanExit(t *testing.T) {
	for _, tt := range []struct {
		name string
		// afterShutdown is what the start hook does once it has asked for
		// shutdown.
		afterShutdown func(context.Context) error
	}{
		// Run cancels the start, and the hook returns that cancellation.
		{name: "hook_waits_for_its_context", afterShutdown: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}},
		// The hook is back before Run can cancel the start, so the request
		// itself must keep the next hook from starting.
		{name: "hook_returns", afterShutdown: func(context.Context) error { return nil }},
		// A hook that fails after it asked for shutdown is a clean exit too,
		// even when it returns before Run can cancel the start.
		{name: "hook_fails_at_once", afterShutdown: func(context.Context) error {
			return errors.New("publish readiness: read-only directory")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var stopped stopLog
				started := false
				app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle, shutdown fx.Shutdowner) {
					lc.Append(stopped.hook("store"))
					lc.Append(fx.Hook{OnStart: func(ctx context.Context) error {
						if err := shutdown.Shutdown(); err != nil {
							return err
						}
						return tt.afterShutdown(ctx)
					}})
					lc.Append(fx.Hook{OnStart: func(context.Context) error {
						started = true
						return nil
					}})
				}))
				require.NoError(t, err)

				require.NoError(t, app.Run(t.Context()))
				require.False(t, started, "a start hook ran after shutdown was requested")
				require.Equal(t, stopLog{"store"}, stopped)
			})
		})
	}
}

// A Stop called while Run starts the application ends the start, like a
// shutdown request. Run then reports how the cleanup went and drops the error
// of the start hook that was running. The Stop that came first runs the stop
// hooks, and Run must still report their failure.
func TestRunReportsOnlyTheCleanupWhenStopIsCalledDuringStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		unflushed := errors.New("flush store: disk full")
		portTaken := errors.New("listen: address already in use")
		flushes := 0
		var app *lifecycle.App
		stopResult := make(chan error, 1)
		app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) {
			lc.Append(fx.Hook{OnStop: func(context.Context) error {
				flushes++
				return unflushed
			}})
			lc.Append(fx.Hook{OnStart: func(context.Context) error {
				go func() { stopResult <- app.Stop(t.Context()) }()
				// Stop has been called and waits for this hook to return.
				synctest.Wait()
				return portTaken
			}})
		}))
		require.NoError(t, err)

		err = app.Run(t.Context())
		require.ErrorIs(t, err, unflushed)
		require.NotErrorIs(t, err, portTaken)
		require.ErrorIs(t, <-stopResult, unflushed)
		require.Equal(t, 1, flushes, "the stop hook must run once, whichever call ran it")
	})
}

// A start hook may wait for its context. Run must cancel the start when Stop
// is called. Otherwise Stop waits for the hook, and the hook waits for a
// cancellation that never comes.
func TestRunCancelsTheStartWhenStopIsCalled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopped stopLog
		var app *lifecycle.App
		stopResult := make(chan error, 1)
		app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) {
			lc.Append(stopped.hook("store"))
			lc.Append(fx.Hook{OnStart: func(ctx context.Context) error {
				go func() { stopResult <- app.Stop(t.Context()) }()
				<-ctx.Done()
				return ctx.Err()
			}})
		}))
		require.NoError(t, err)

		require.NoError(t, app.Run(t.Context()))
		require.NoError(t, <-stopResult)
		require.Equal(t, stopLog{"store"}, stopped)
	})
}

// A Stop called while Run is serving releases everything the application
// holds, so Run must return instead of waiting for its context.
func TestRunReturnsWhenStopIsCalled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopped stopLog
		app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) {
			lc.Append(stopped.hook("store"))
		}))
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { done <- app.Run(t.Context()) }()
		synctest.Wait()

		require.NoError(t, app.Stop(t.Context()))
		require.NoError(t, <-done)
		require.Equal(t, stopLog{"store"}, stopped)
	})
}

func TestStopSkipsLaterHooksOnceDeadlinePasses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopped stopLog
		unjoined := errors.New("workers did not stop")
		ctx, cancel := context.WithCancel(t.Context())
		app, err := lifecycle.New(ctx, nil,
			fx.StopTimeout(time.Minute),
			fx.Invoke(func(lc fx.Lifecycle) {
				// The store a stuck worker may still be writing to.
				lc.Append(stopped.hook("store"))
				lc.Append(fx.Hook{OnStop: func(ctx context.Context) error {
					<-ctx.Done()
					return errors.Join(unjoined, ctx.Err())
				}})
			}),
		)
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() { done <- app.Run(ctx) }()
		synctest.Wait()
		cancel()
		err = <-done
		// Nothing may run once Run has returned.
		synctest.Wait()

		require.ErrorIs(t, err, unjoined)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "1 stop hooks did not run")
		require.Empty(t, stopped, "the store closed while a worker was still running")
	})
}

type oneShotParams struct {
	fx.In

	Second *second
}

func TestOneShotRunsFunctionBetweenStartAndStop(t *testing.T) {
	var order []string
	boom := errors.New("issue not found")
	component := func(name string) fx.Hook {
		return fx.Hook{
			OnStart: func(context.Context) error { order = append(order, "start "+name); return nil },
			OnStop:  func(context.Context) error { order = append(order, "stop "+name); return nil },
		}
	}

	err := lifecycle.OneShot(t.Context(),
		func(_ context.Context, p oneShotParams) error {
			require.NotNil(t, p.Second)
			order = append(order, "run")
			return boom
		},
		fx.Provide(
			func(lc fx.Lifecycle) *first {
				lc.Append(component("first"))
				return &first{}
			},
			func(lc fx.Lifecycle, _ *first) *second {
				lc.Append(component("second"))
				return &second{}
			},
			func(lc fx.Lifecycle) *third {
				lc.Append(component("third"))
				return &third{}
			},
		),
	)

	require.Same(t, boom, err, "callers match on the function.s own error value")
	require.Equal(t, []string{"start first", "start second", "run", "stop second", "stop first"}, order,
		"a component the function does not ask for is never built")
}

func TestOneShotSkipsFunctionWhenConstructorFails(t *testing.T) {
	var stopped stopLog
	boom := errors.New("daemon unreachable")
	ran := false

	err := lifecycle.OneShot(t.Context(),
		func(context.Context, oneShotParams) error {
			ran = true
			return nil
		},
		fx.Provide(
			func(lc fx.Lifecycle) *first {
				lc.Append(stopped.hook("first"))
				return &first{}
			},
			func(*first) (*second, error) { return nil, boom },
		),
	)

	require.Same(t, boom, err)
	require.False(t, ran)
	require.Equal(t, stopLog{"first"}, stopped)
}

// fx returns from a canceled start while the start hook it was running is
// still going. Stopping must wait for that hook, or a component is stopped
// while it is still starting.
func TestRunWaitsForStartHookInFlightBeforeStopping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		events := make(chan string, 2)
		app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) {
			lc.Append(fx.Hook{
				OnStart: func(context.Context) error {
					close(entered)
					<-release
					events <- "started"
					return nil
				},
				OnStop: func(context.Context) error {
					events <- "stopped"
					return nil
				},
			})
		}))
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- app.Run(ctx) }()
		<-entered
		cancel()
		synctest.Wait()
		require.Empty(t, events, "the stop hook ran while the start hook was still running")

		close(release)
		require.NoError(t, <-done)
		require.Equal(t, "started", <-events)
		require.Equal(t, "stopped", <-events)
	})
}

// A stop that ran out of time left a hook unfinished. A retry must not run
// the hooks after it, which would close what the unfinished hook is using,
// and must not report success when that hook was the last one.
func TestStopIsFinalOnceDeadlinePassesInAHook(t *testing.T) {
	for _, tt := range []struct {
		name string
		// storeHook registers a stop hook that runs after the unfinished one.
		storeHook bool
	}{
		{name: "hooks_left", storeHook: true},
		{name: "last_hook"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var stopped stopLog
				unjoined := errors.New("workers did not stop")
				app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) {
					if tt.storeHook {
						lc.Append(stopped.hook("store"))
					}
					lc.Append(fx.Hook{OnStop: func(ctx context.Context) error {
						<-ctx.Done()
						return errors.Join(unjoined, ctx.Err())
					}})
				}))
				require.NoError(t, err)
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				require.ErrorIs(t, app.Stop(ctx), unjoined)

				err = app.Stop(t.Context())

				require.ErrorIs(t, err, unjoined)
				require.ErrorContains(t, err, "no stop hook ran, because an earlier Stop ran out of time")
				require.Empty(t, stopped, "a retried stop closed the store under the unfinished hook")
			})
		})
	}
}

func TestStopRunsHooksAfterCallWhoseContextHadEnded(t *testing.T) {
	var stopped stopLog
	app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) {
		lc.Append(stopped.hook("store"))
		lc.Append(stopped.hook("server"))
	}))
	require.NoError(t, err)
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorContains(t, app.Stop(ended), "2 stop hooks did not run")
	require.Empty(t, stopped)

	require.NoError(t, app.Stop(t.Context()))

	require.Equal(t, stopLog{"server", "store"}, stopped)
}

// Stop waits for the start hook that is running. The start hooks after it
// must not run, and the stop hooks must still run although the deadline of
// that Stop passed while it waited.
func TestStopDuringStartFailsTheStartAndReleasesEverything(t *testing.T) {
	for _, tt := range []struct {
		name string
		// laterHook registers a start hook after the one Stop interrupts.
		laterHook bool
	}{
		{name: "another_start_hook_follows", laterHook: true},
		{name: "last_start_hook"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var stopped stopLog
				entered, release := make(chan struct{}), make(chan struct{})
				laterStarted := false
				app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) {
					lc.Append(stopped.hook("store"))
					lc.Append(fx.Hook{OnStart: func(context.Context) error {
						close(entered)
						<-release
						return nil
					}})
					if tt.laterHook {
						lc.Append(fx.Hook{OnStart: func(context.Context) error {
							laterStarted = true
							return nil
						}})
					}
				}))
				require.NoError(t, err)
				startErr := make(chan error, 1)
				go func() { startErr <- app.Start(t.Context()) }()
				<-entered

				stopCtx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				stopDone := make(chan struct{})
				go func() {
					defer close(stopDone)
					_ = app.Stop(stopCtx)
				}()
				synctest.Wait()
				<-stopCtx.Done()
				close(release)

				require.ErrorContains(t, <-startErr, "Stop was called before Start returned")
				<-stopDone
				require.False(t, laterStarted, "a start hook ran after Stop was called")
				require.Equal(t, stopLog{"store"}, stopped)
			})
		})
	}
}

func TestStartAfterStopRunsNoStartHook(t *testing.T) {
	started := false
	app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) {
		lc.Append(fx.Hook{OnStart: func(context.Context) error {
			started = true
			return nil
		}})
	}))
	require.NoError(t, err)
	require.NoError(t, app.Stop(t.Context()))

	err = app.Start(t.Context())

	require.ErrorContains(t, err, "Stop was called before Start returned")
	require.False(t, started)
}
