package lifecycle_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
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
		require.ErrorContains(t, err, "1 of the stop hooks did not run")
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
	require.ErrorContains(t, app.Stop(ended), "2 of the stop hooks did not run")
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

// stuckHook is a stop hook that is still running when the stop's deadline
// passes, and reports failure once it does.
func stuckHook(failure error) fx.Hook {
	return fx.Hook{OnStop: func(ctx context.Context) error {
		<-ctx.Done()
		return errors.Join(failure, ctx.Err())
	}}
}

// A host reacts to a stop that left hooks unfinished, so every path that runs
// a stop reports it the same way. A stop that only failed is a different
// outcome: everything was released.
func TestStopThatRunsOutOfTimeIsErrStopUnfinished(t *testing.T) {
	unjoined := errors.New("workers did not stop")
	unflushed := errors.New("flush store: disk full")
	boom := errors.New("open index: disk full")
	for _, path := range []struct {
		name string
		// stop registers hook in an application and returns what the stop
		// that ran the hook reported.
		stop func(t *testing.T, hook fx.Hook) error
	}{
		{name: "stop", stop: func(t *testing.T, hook fx.Hook) error {
			t.Helper()
			app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) { lc.Append(hook) }))
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			return app.Stop(ctx)
		}},
		{name: "new_unwind", stop: func(t *testing.T, hook fx.Hook) error {
			t.Helper()
			_, err := lifecycle.New(t.Context(), nil,
				fx.StopTimeout(time.Minute),
				fx.Invoke(func(lc fx.Lifecycle) error {
					lc.Append(hook)
					return boom
				}),
			)
			require.ErrorIs(t, err, boom)
			return err
		}},
		{name: "start_unwind", stop: func(t *testing.T, hook fx.Hook) error {
			t.Helper()
			app, err := lifecycle.New(t.Context(), nil,
				fx.StopTimeout(time.Minute),
				fx.Invoke(func(lc fx.Lifecycle) {
					lc.Append(hook)
					lc.Append(fx.StartHook(func() error { return boom }))
				}),
			)
			require.NoError(t, err)
			err = app.Start(t.Context())
			require.ErrorIs(t, err, boom)
			return err
		}},
	} {
		t.Run(path.name+"/deadline_passes", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				err := path.stop(t, stuckHook(unjoined))

				require.ErrorIs(t, err, lifecycle.ErrStopUnfinished)
				require.ErrorIs(t, err, unjoined)
			})
		})
		t.Run(path.name+"/hook_fails_in_time", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				err := path.stop(t, fx.StopHook(func() error { return unflushed }))

				require.ErrorIs(t, err, unflushed)
				require.NotErrorIs(t, err, lifecycle.ErrStopUnfinished)
			})
		})
	}
}

// A start hook that stopped what it had built and ran out of time returns
// that error. The application must then release nothing, because the
// unfinished work may still be using it, and must say so even when a stop was
// asked for during the start, which otherwise makes the exit a clean one.
func TestStartHookThatLeftAStopUnfinishedKeepsEveryStopHookFromRunning(t *testing.T) {
	for _, tt := range []struct {
		name string
		// shutdown makes the start hook ask for shutdown before it fails.
		shutdown bool
		start    func(*lifecycle.App, context.Context) error
	}{
		{name: "run", start: (*lifecycle.App).Run},
		{name: "run_with_stop_asked_during_start", shutdown: true, start: (*lifecycle.App).Run},
		{name: "start", start: (*lifecycle.App).Start},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var stopped stopLog
				backendStuck := fmt.Errorf("stop backend: %w", lifecycle.ErrStopUnfinished)
				app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle, shutdown fx.Shutdowner) {
					lc.Append(stopped.hook("store"))
					lc.Append(fx.Hook{OnStart: func(context.Context) error {
						if tt.shutdown {
							if err := shutdown.Shutdown(); err != nil {
								return err
							}
						}
						return backendStuck
					}})
					lc.Append(stopped.hook("server"))
				}))
				require.NoError(t, err)

				err = tt.start(app, t.Context())

				require.ErrorIs(t, err, backendStuck)
				require.ErrorContains(t, err, "no stop hook ran, because a start hook left a stop unfinished")
				require.Empty(t, stopped, "the store closed under the work the start hook left unfinished")

				// The state is final, as after a Stop that ran out of time.
				require.ErrorIs(t, app.Stop(t.Context()), backendStuck)
				require.Empty(t, stopped, "a later Stop closed the store under the unfinished work")
			})
		})
	}
}

// A daemon builds its backend inside a start hook, and is asked to stop while
// the backend is being built. The backend's constructor fails with the
// cancellation, and the backend cannot be unwound in time. The daemon must
// report that, keep what the backend still uses, and take one stop timeout
// for all of it.
func TestRunReportsNestedBuildThatCouldNotBeUnwoundInTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopped stopLog
		unjoined := errors.New("backend workers did not stop")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		outer, err := lifecycle.New(ctx, nil,
			fx.StopTimeout(time.Minute),
			fx.Invoke(func(lc fx.Lifecycle) {
				// The store the backend's unfinished hook may still be using.
				lc.Append(stopped.hook("store"))
				lc.Append(fx.Hook{OnStart: func(ctx context.Context) error {
					_, err := lifecycle.New(ctx, nil,
						fx.StopTimeout(time.Minute),
						fx.Provide(
							func(lc fx.Lifecycle) *first {
								lc.Append(stuckHook(unjoined))
								return &first{}
							},
							func(*first) (*second, error) {
								<-ctx.Done()
								return nil, context.Cause(ctx)
							},
						),
						fx.Invoke(func(*second) {}),
					)
					return err
				}})
			}),
		)
		require.NoError(t, err)

		began := time.Now()
		done := make(chan error, 1)
		go func() { done <- outer.Run(ctx) }()
		synctest.Wait()
		cancel()
		err = <-done

		require.ErrorIs(t, err, lifecycle.ErrStopUnfinished)
		require.ErrorIs(t, err, unjoined)
		require.Empty(t, stopped, "the store closed under the backend's unfinished stop hook")
		require.Equal(t, time.Minute, time.Since(began), "the nested unwinding and the daemon's own share one stop timeout")
	})
}

// What a nested application's unwinding takes is taken from the unwinding of
// the application whose start hook built it, so both end within one stop
// timeout. Here the nested stop takes 40 seconds of a minute, and the outer
// one must give up 20 seconds later.
func TestNestedUnwindingSharesTheOuterStopTimeout(t *testing.T) {
	boom := errors.New("open index: disk full")
	for _, tt := range []struct {
		name string
		// nested builds an application holding hook under ctx and fails.
		nested func(ctx context.Context, hook fx.Hook) error
	}{
		{name: "new_fails", nested: func(ctx context.Context, hook fx.Hook) error {
			_, err := lifecycle.New(ctx, nil,
				fx.StopTimeout(time.Minute),
				fx.Invoke(func(lc fx.Lifecycle) error {
					lc.Append(hook)
					return boom
				}),
			)
			return err
		}},
		{name: "start_fails", nested: func(ctx context.Context, hook fx.Hook) error {
			app, err := lifecycle.New(ctx, nil,
				fx.StopTimeout(time.Minute),
				fx.Invoke(func(lc fx.Lifecycle) {
					lc.Append(hook)
					lc.Append(fx.StartHook(func() error { return boom }))
				}),
			)
			if err != nil {
				return err
			}
			// A host starts the nested application under a context that
			// outlives the hook.
			return app.Start(context.WithoutCancel(ctx))
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var stopped stopLog
				unjoined := errors.New("workers did not stop")
				outer, err := lifecycle.New(t.Context(), nil,
					fx.StopTimeout(time.Minute),
					fx.Invoke(func(lc fx.Lifecycle) {
						lc.Append(stopped.hook("store"))
						lc.Append(stuckHook(unjoined))
						lc.Append(fx.Hook{OnStart: func(ctx context.Context) error {
							return tt.nested(ctx, fx.StopHook(func() { time.Sleep(40 * time.Second) }))
						}})
					}),
				)
				require.NoError(t, err)

				began := time.Now()
				err = outer.Run(t.Context())

				require.ErrorIs(t, err, boom)
				require.ErrorIs(t, err, unjoined)
				require.ErrorIs(t, err, lifecycle.ErrStopUnfinished)
				require.Equal(t, time.Minute, time.Since(began))
				require.Empty(t, stopped)
			})
		})
	}
}

// A nested application may keep running under a context derived from the
// start hook's. Once the hook has returned, that context no longer ties the
// nested application to the outer stop timeout. Here the outer timeout is 10
// seconds, and the nested application's own minute must cover a stop hook
// that takes 40 seconds.
func TestNestedApplicationOutlivingItsStartHookStopsOnItsOwnTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopped stopLog
		var shutdown fx.Shutdowner
		innerDone := make(chan error, 1)
		outer, err := lifecycle.New(t.Context(), nil,
			fx.StopTimeout(10*time.Second),
			fx.Invoke(func(lc fx.Lifecycle) {
				lc.Append(fx.Hook{OnStart: func(ctx context.Context) error {
					inner, err := lifecycle.New(ctx, nil,
						fx.StopTimeout(time.Minute),
						fx.Populate(&shutdown),
						fx.Invoke(func(lc fx.Lifecycle) {
							lc.Append(stopped.hook("store"))
							lc.Append(fx.StopHook(func() { time.Sleep(40 * time.Second) }))
						}),
					)
					if err != nil {
						return err
					}
					go func() { innerDone <- inner.Run(context.WithoutCancel(ctx)) }()
					return nil
				}})
			}),
		)
		require.NoError(t, err)
		require.NoError(t, outer.Start(t.Context()))

		require.NoError(t, shutdown.Shutdown())

		require.NoError(t, <-innerDone)
		require.Equal(t, stopLog{"store"}, stopped)
	})
}

// A start hook may build nested applications on several goroutines. Their
// unwindings share the hook's stop timeout by the clock: time that two of
// them take together counts once, and one that begins while another runs
// gets only what is left. The first nested stop takes 40 seconds of a minute
// in both cases.
func TestNestedUnwindingsThatOverlapShareTheOuterStopTimeout(t *testing.T) {
	boom := errors.New("open index: disk full")
	innerStuck := errors.New("backend workers did not stop")
	outerStuck := errors.New("workers did not stop")
	// failedBuild builds a nested application that holds hook, and fails.
	failedBuild := func(ctx context.Context, hook fx.Hook) error {
		_, err := lifecycle.New(ctx, nil,
			fx.StopTimeout(time.Minute),
			fx.Invoke(func(lc fx.Lifecycle) error {
				lc.Append(hook)
				return boom
			}),
		)
		return err
	}
	for _, tt := range []struct {
		name string
		// delay is how long after the first build the second one fails.
		delay time.Duration
		// secondStuck gives the second nested application a stop hook that
		// runs until its deadline. Otherwise its stop takes 40 seconds too.
		secondStuck bool
		// gaveUp is the hook that must be running when the minute ends.
		gaveUp error
	}{
		// Both nested stops end after 40 seconds, so the outer one has 20.
		{name: "at_the_same_time", gaveUp: outerStuck},
		// The second nested stop begins with 30 seconds left.
		{name: "one_while_the_other_runs", delay: 30 * time.Second, secondStuck: true, gaveUp: innerStuck},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var stopped stopLog
				slow := fx.StopHook(func() { time.Sleep(40 * time.Second) })
				second := slow
				if tt.secondStuck {
					second = stuckHook(innerStuck)
				}
				outer, err := lifecycle.New(t.Context(), nil,
					fx.StopTimeout(time.Minute),
					fx.Invoke(func(lc fx.Lifecycle) {
						lc.Append(stopped.hook("store"))
						lc.Append(stuckHook(outerStuck))
						lc.Append(fx.Hook{OnStart: func(ctx context.Context) error {
							var firstErr, secondErr error
							var builds sync.WaitGroup
							builds.Go(func() { firstErr = failedBuild(ctx, slow) })
							builds.Go(func() {
								time.Sleep(tt.delay)
								secondErr = failedBuild(ctx, second)
							})
							builds.Wait()
							return errors.Join(firstErr, secondErr)
						}})
					}),
				)
				require.NoError(t, err)

				began := time.Now()
				err = outer.Run(t.Context())

				require.ErrorIs(t, err, boom)
				require.ErrorIs(t, err, lifecycle.ErrStopUnfinished)
				require.ErrorIs(t, err, tt.gaveUp)
				require.Equal(t, time.Minute, time.Since(began))
				require.Empty(t, stopped)
			})
		})
	}
}

// A caller that treats a canceled build as a clean exit must still learn that
// releasing what was built failed. The cause here is a join, as a constructor
// may return, so the shape of the error cannot tell the two apart.
func TestFailedUnwindingIsReportedApartFromItsCause(t *testing.T) {
	canceled := errors.Join(errors.New("checkpoint store"), context.Canceled)
	unreleased := errors.New("close store: disk full")
	release := fx.StopHook(func() error { return unreleased })
	startHookFails := fx.Invoke(func(lc fx.Lifecycle) {
		lc.Append(release)
		lc.Append(fx.StartHook(func() error { return canceled }))
	})
	for _, tt := range []struct {
		name string
		fail func(ctx context.Context) error
	}{
		{name: "new", fail: func(ctx context.Context) error {
			_, err := lifecycle.New(ctx, nil, fx.Invoke(func(lc fx.Lifecycle) error {
				lc.Append(release)
				return canceled
			}))
			return err
		}},
		{name: "start", fail: func(ctx context.Context) error {
			app, err := lifecycle.New(ctx, nil, startHookFails)
			if err != nil {
				return err
			}
			return app.Start(ctx)
		}},
		{name: "run", fail: func(ctx context.Context) error {
			app, err := lifecycle.New(ctx, nil, startHookFails)
			if err != nil {
				return err
			}
			return app.Run(ctx)
		}},
		{name: "one_shot", fail: func(ctx context.Context) error {
			return lifecycle.OneShot(ctx,
				func(context.Context, *first) error { return canceled },
				fx.Provide(func(lc fx.Lifecycle) *first {
					lc.Append(release)
					return &first{}
				}),
			)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.fail(t.Context())

			unwound, ok := errors.AsType[*lifecycle.UnwindError](err)
			require.True(t, ok, "the failed release must be readable apart from its cause: %v", err)
			require.Same(t, canceled, unwound.Cause)
			require.ErrorIs(t, unwound.Unwind, unreleased)
			require.NotErrorIs(t, unwound.Unwind, context.Canceled)
			require.ErrorIs(t, err, context.Canceled)
			require.ErrorIs(t, err, unreleased)
			require.EqualError(t, err, "checkpoint store\ncontext canceled\nclose store: disk full")
		})
	}
}

func TestRunReturnsExitErrorForNonZeroShutdownExitCode(t *testing.T) {
	t.Run("non-zero exit code after startup", func(t *testing.T) {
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

			require.NoError(t, shutdown.Shutdown(fx.ExitCode(2)))
			// A second shutdown request must not overwrite the first exit code.
			require.NoError(t, shutdown.Shutdown(fx.ExitCode(5)))

			err = <-done
			exitErr, ok := errors.AsType[*lifecycle.ExitError](err)
			require.True(t, ok, "expected *lifecycle.ExitError, got %v", err)
			require.Equal(t, 2, exitErr.Code)
			require.Equal(t, stopLog{"server"}, stopped)
		})
	})

	t.Run("zero exit code returns nil", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var shutdown fx.Shutdowner
			app, err := lifecycle.New(t.Context(), nil, fx.Populate(&shutdown))
			require.NoError(t, err)

			done := make(chan error, 1)
			go func() { done <- app.Run(t.Context()) }()
			synctest.Wait()

			require.NoError(t, shutdown.Shutdown(fx.ExitCode(0)))
			require.NoError(t, <-done)
		})
	})

	t.Run("last exit code option in one call wins", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var shutdown fx.Shutdowner
			app, err := lifecycle.New(t.Context(), nil, fx.Populate(&shutdown))
			require.NoError(t, err)

			done := make(chan error, 1)
			go func() { done <- app.Run(t.Context()) }()
			synctest.Wait()

			require.NoError(t, shutdown.Shutdown(fx.ExitCode(1), fx.ExitCode(3)))
			exitErr, ok := errors.AsType[*lifecycle.ExitError](<-done)
			require.True(t, ok)
			require.Equal(t, 3, exitErr.Code)
		})
	})

	t.Run("non-zero exit code during startup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var stopped stopLog
			ranSecond := false
			app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle, shutdown fx.Shutdowner) {
				lc.Append(stopped.hook("store"))
				lc.Append(fx.Hook{OnStart: func(context.Context) error {
					return shutdown.Shutdown(fx.ExitCode(4))
				}})
				lc.Append(fx.Hook{OnStart: func(context.Context) error {
					ranSecond = true
					return nil
				}})
			}))
			require.NoError(t, err)

			err = app.Run(t.Context())
			exitErr, ok := errors.AsType[*lifecycle.ExitError](err)
			require.True(t, ok, "expected *lifecycle.ExitError, got %v", err)
			require.Equal(t, 4, exitErr.Code)
			require.False(t, ranSecond)
			require.Equal(t, stopLog{"store"}, stopped)
		})
	})

	t.Run("stop hook failure wraps ExitError in UnwindError", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			closeErr := errors.New("close store: disk full")
			var shutdown fx.Shutdowner
			app, err := lifecycle.New(t.Context(), nil,
				fx.Populate(&shutdown),
				fx.Invoke(func(lc fx.Lifecycle) {
					lc.Append(fx.StopHook(func() error { return closeErr }))
				}),
			)
			require.NoError(t, err)

			done := make(chan error, 1)
			go func() { done <- app.Run(t.Context()) }()
			synctest.Wait()

			require.NoError(t, shutdown.Shutdown(fx.ExitCode(7)))
			err = <-done
			unwound, ok := errors.AsType[*lifecycle.UnwindError](err)
			require.True(t, ok, "expected *lifecycle.UnwindError, got %v", err)
			exitErr, ok := errors.AsType[*lifecycle.ExitError](unwound.Cause)
			require.True(t, ok, "expected Cause to be *lifecycle.ExitError, got %v", unwound.Cause)
			require.Equal(t, 7, exitErr.Code)
			require.ErrorIs(t, unwound.Unwind, closeErr)
			require.ErrorIs(t, err, closeErr)
		})
	})

	t.Run("start hook returning ErrStopUnfinished after non-zero Shutdown keeps both", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var stopped stopLog
			app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle, shutdown fx.Shutdowner) {
				lc.Append(stopped.hook("store"))
				lc.Append(fx.Hook{OnStart: func(context.Context) error {
					if err := shutdown.Shutdown(fx.ExitCode(6)); err != nil {
						return err
					}
					return lifecycle.ErrStopUnfinished
				}})
			}))
			require.NoError(t, err)

			err = app.Run(t.Context())
			require.ErrorIs(t, err, lifecycle.ErrStopUnfinished)
			exitErr, ok := errors.AsType[*lifecycle.ExitError](err)
			require.True(t, ok, "expected *lifecycle.ExitError, got %v", err)
			require.Equal(t, 6, exitErr.Code)
			require.Empty(t, stopped, "stop hooks must not run after ErrStopUnfinished")
		})
	})
}
