package lifecycle_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"go.kenn.io/kit/lifecycle"
)

// states maps each worker in the snapshot to its state.
func states(snapshot []lifecycle.WorkerSnapshot) map[string]lifecycle.WorkerState {
	byName := map[string]lifecycle.WorkerState{}
	for _, worker := range snapshot {
		byName[worker.Name] = worker.State
	}
	return byName
}

func TestWorkersWaitJoinsWorkersThatStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := lifecycle.NewWorkers()
		ctx, cancel := context.WithCancel(t.Context())
		exited := false
		require.True(t, workers.Go("sync", func() {
			<-ctx.Done()
			exited = true
		}))

		cancel()
		require.NoError(t, workers.Wait(t.Context()))
		require.True(t, exited, "Wait returned before the worker exited")
		require.False(t, workers.Go("late", func() {}), "a stopped group accepted a worker")
	})
}

func TestWorkersWaitNamesWorkersStillRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := lifecycle.NewWorkers()
		release := make(chan struct{})
		workers.Go("federation", func() { <-release })
		workers.Go("backup", func() { <-release })
		workers.Go("sweeper", func() {})
		// Let the sweeper return before the group begins to stop.
		synctest.Wait()

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		err := workers.Wait(ctx)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "workers did not stop: backup, federation:")
		require.Equal(t, map[string]lifecycle.WorkerState{
			"backup":     lifecycle.WorkerRunning,
			"federation": lifecycle.WorkerRunning,
			"sweeper":    lifecycle.WorkerCompleted,
		}, states(workers.Snapshot()), "the snapshot must name the same stragglers as Wait")
		close(release)
	})
}

func TestHeldWorkersStartWithApplicationAndStopBeforeItsDependencies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := lifecycle.NewWorkers()
		workers.Hold()
		ctx, cancel := context.WithCancel(t.Context())
		var mu sync.Mutex
		var events []string
		record := func(event string) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, event)
		}
		worker := func(name string) func() {
			return func() {
				record(name + " started")
				<-ctx.Done()
				record(name + " exited")
			}
		}
		require.True(t, workers.Go("held", worker("held")))

		app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) {
			lc.Append(fx.Hook{
				OnStart: func(context.Context) error {
					record("ready")
					return nil
				},
				OnStop: func(context.Context) error {
					record("store closed")
					return nil
				},
			})
			workers.Attach(lc)
			lc.Append(fx.Hook{OnStop: func(context.Context) error {
				cancel()
				return nil
			}})
		}))
		require.NoError(t, err)
		synctest.Wait()
		require.Empty(t, events, "a held worker started before the application did")

		require.NoError(t, app.Start(t.Context()))
		synctest.Wait()
		require.True(t, workers.Go("late", worker("late")))
		synctest.Wait()
		require.Equal(t, []string{"ready", "held started", "late started"}, events)

		events = nil
		require.NoError(t, app.Stop(t.Context()))
		require.Len(t, events, 3)
		require.ElementsMatch(t, []string{"held exited", "late exited"}, events[:2])
		require.Equal(t, "store closed", events[2])
	})
}

func TestHeldWorkersNeverStartWhenGroupStopsFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := lifecycle.NewWorkers()
		workers.Hold()
		ran := false
		require.True(t, workers.Go("held", func() { ran = true }))

		require.NoError(t, workers.Wait(t.Context()))
		app, err := lifecycle.New(t.Context(), nil, fx.Invoke(workers.Attach))
		require.NoError(t, err)
		require.NoError(t, app.Start(t.Context()))
		synctest.Wait()

		require.False(t, ran, "a worker held before an early stop started anyway")
		require.NoError(t, app.Stop(t.Context()))
	})
}

func TestStuckWorkerIsNamedAndKeepsItsDependenciesOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := lifecycle.NewWorkers()
		workers.Hold()
		release := make(chan struct{})
		workers.Go("github-sync", func() { <-release })
		var stopped stopLog

		app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) {
			lc.Append(stopped.hook("store"))
			workers.Attach(lc)
		}))
		require.NoError(t, err)
		require.NoError(t, app.Start(t.Context()))

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		err = app.Stop(ctx)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "workers did not stop: github-sync:")
		require.Empty(t, stopped, "the store closed under a worker that was still running")
		close(release)
	})
}

func TestSnapshotFollowsWorkerFromPendingToCompleted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A synctest bubble starts its clock at this instant.
		start := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
		workers := lifecycle.NewWorkers()
		require.True(t, workers.Pending("index", "loading the embedding model"))
		require.Equal(t, []lifecycle.WorkerSnapshot{
			{Name: "index", State: lifecycle.WorkerPending, Reason: "loading the embedding model"},
		}, workers.Snapshot())

		time.Sleep(2 * time.Second)
		release := make(chan struct{})
		require.True(t, workers.Go("index", func() { <-release }))
		require.False(t, workers.Pending("index", "restarting"), "a running worker was recorded as pending")
		running := workers.Snapshot()
		require.Len(t, running, 1, "the worker must replace its pending record")
		require.Equal(t, lifecycle.WorkerRunning, running[0].State)
		require.Empty(t, running[0].Reason)
		require.Equal(t, start.Add(2*time.Second), running[0].StartedAt.UTC())
		require.Zero(t, running[0].FinishedAt)

		time.Sleep(3 * time.Second)
		close(release)
		synctest.Wait()
		finished := workers.Snapshot()
		require.Len(t, finished, 1)
		require.Equal(t, lifecycle.WorkerCompleted, finished[0].State)
		require.Equal(t, start.Add(2*time.Second), finished[0].StartedAt.UTC())
		require.Equal(t, start.Add(5*time.Second), finished[0].FinishedAt.UTC())
		require.NoError(t, finished[0].Err)
	})
}

func TestFailedWorkerIsRecordedAndLeavesOthersRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		workers := lifecycle.NewWorkers()
		workers.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
		release := make(chan struct{})
		defer close(release)
		workers.Go("steady", func() { <-release })
		boom := errors.New("remote rejected the push")
		workers.GoErr("sync", func() error { return boom })

		<-workers.Failure()

		require.ErrorIs(t, workers.Err(), boom)
		require.ErrorContains(t, workers.Err(), "worker sync:")
		snapshot := workers.Snapshot()
		require.Equal(t, map[string]lifecycle.WorkerState{
			"steady": lifecycle.WorkerRunning,
			"sync":   lifecycle.WorkerFailed,
		}, states(snapshot))
		require.Same(t, boom, snapshot[1].Err)
		require.Contains(t, logs.String(), `msg="worker failed" worker=sync error="remote rejected the push"`)
	})
}

func TestPanickingWorkerIsRecordedAsFailedWithItsStack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		workers := lifecycle.NewWorkers()
		workers.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
		workers.Go("index", func() { panic("assignment to entry in nil map") })

		<-workers.Failure()
		require.NoError(t, workers.Wait(t.Context()), "a panicking worker was never joined")

		snapshot := workers.Snapshot()
		require.Len(t, snapshot, 1)
		require.Equal(t, lifecycle.WorkerFailed, snapshot[0].State)
		panicked, ok := errors.AsType[*lifecycle.PanicError](snapshot[0].Err)
		require.True(t, ok, "the failure must say the worker panicked: %v", snapshot[0].Err)
		require.Equal(t, "assignment to entry in nil map", panicked.Value)
		require.Contains(t, string(panicked.Stack), "TestPanickingWorkerIsRecordedAsFailedWithItsStack")
		require.Contains(t, logs.String(), `msg="worker panicked" worker=index panic="assignment to entry in nil map"`)
		require.Contains(t, logs.String(), "TestPanickingWorkerIsRecordedAsFailedWithItsStack",
			"the log must carry the stack of the panic")
	})
}

func TestWorkersStoppedByShutdownAreRecordedAsCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := lifecycle.NewWorkers()
		ctx, cancel := context.WithCancel(t.Context())
		unflushed := errors.New("flush pending rows: disk full")
		workers.GoErr("sync", func() error {
			<-ctx.Done()
			return errors.Join(ctx.Err(), unflushed)
		})
		workers.Go("sweeper", func() { <-ctx.Done() })
		workers.Hold()
		workers.Go("backup", func() {})
		workers.Pending("index", "loading the embedding model")

		done := make(chan error, 1)
		go func() { done <- workers.Wait(t.Context()) }()
		synctest.Wait()
		cancel()
		require.NoError(t, <-done)

		snapshot := workers.Snapshot()
		require.Equal(t, map[string]lifecycle.WorkerState{
			"backup":  lifecycle.WorkerCancelled,
			"index":   lifecycle.WorkerCancelled,
			"sweeper": lifecycle.WorkerCancelled,
			"sync":    lifecycle.WorkerCancelled,
		}, states(snapshot))
		require.ErrorIs(t, snapshot[3].Err, unflushed, "a cancelled worker lost the error it returned")
		require.NoError(t, snapshot[2].Err)
		require.NoError(t, workers.Err(), "a cancelled worker was reported as a failure")
		require.False(t, workers.Pending("late", "starting"), "a stopped group recorded a pending worker")
	})
}

func TestHeldWorkerIsPendingUntilTheApplicationStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := lifecycle.NewWorkers()
		workers.Hold()
		release := make(chan struct{})
		defer close(release)
		workers.Go("sync", func() { <-release })
		require.Equal(t, []lifecycle.WorkerSnapshot{
			{Name: "sync", State: lifecycle.WorkerPending, Reason: "held until the application starts"},
		}, workers.Snapshot())

		app, err := lifecycle.New(t.Context(), nil, fx.Invoke(workers.Attach))
		require.NoError(t, err)
		require.NoError(t, app.Start(t.Context()))

		require.Equal(t, map[string]lifecycle.WorkerState{"sync": lifecycle.WorkerRunning}, states(workers.Snapshot()))
	})
}

// gatedWriter holds every write until gate is closed, like a log sink that
// is slow to accept a line.
type gatedWriter struct {
	gate <-chan struct{}
	bytes.Buffer
}

func (w *gatedWriter) Write(p []byte) (int, error) {
	<-w.gate
	return w.Buffer.Write(p)
}

// A host names a worker after one request. Those records must not pile up,
// and the worker must still be logged, reported and joined under its name.
func TestTransientWorkerLeavesNoRecordOnceItEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		workers := lifecycle.NewWorkers()
		workers.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
		release := make(chan struct{})
		rejected := errors.New("remote rejected the push")
		for name, run := range map[string]func() error{
			"request:1": func() error { return nil },
			"request:2": func() error { return rejected },
			"request:3": func() error { panic("assignment to entry in nil map") },
			"request:4": func() error { <-release; return nil },
		} {
			require.True(t, workers.Add(lifecycle.Worker{Name: name, Run: run, Transient: true}))
		}
		synctest.Wait()

		require.Equal(t, map[string]lifecycle.WorkerState{"request:4": lifecycle.WorkerRunning},
			states(workers.Snapshot()), "only the worker still running may have a record")
		require.Contains(t, logs.String(), `msg="worker failed" worker=request:2 error="remote rejected the push"`)
		require.Contains(t, logs.String(), `msg="worker panicked" worker=request:3 panic="assignment to entry in nil map"`)
		// Either failed worker may be the first.
		require.Regexp(t, `^worker request:[23]: `, workers.Err(), "a transient worker's failure must carry its name")

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		err := workers.Wait(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "workers did not stop: request:4:")

		close(release)
		require.NoError(t, workers.Wait(t.Context()))
		require.Empty(t, workers.Snapshot())
	})
}

// A host wakes its own waiters from Finished. They must read the final
// record, also while the failure is still being written to the log, and Wait
// must still hold until that write is done.
func TestFinishedRunsOnceTheRecordIsFinalAndBeforeTheFailureIsLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A synctest bubble starts its clock at this instant.
		start := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
		written := make(chan struct{})
		logs := &gatedWriter{gate: written}
		workers := lifecycle.NewWorkers()
		workers.SetLogger(slog.New(slog.NewTextHandler(logs, nil)))
		rejected := errors.New("remote rejected the push")
		type report struct {
			final    lifecycle.WorkerSnapshot
			snapshot []lifecycle.WorkerSnapshot
		}
		reports := make(chan report, 1)
		require.True(t, workers.Add(lifecycle.Worker{
			Name: "sync",
			Run: func() error {
				time.Sleep(3 * time.Second)
				return rejected
			},
			Finished: func(final lifecycle.WorkerSnapshot) {
				reports <- report{final: final, snapshot: workers.Snapshot()}
			},
		}))

		got := <-reports
		require.Equal(t, lifecycle.WorkerFailed, got.final.State)
		require.Same(t, rejected, got.final.Err)
		require.Equal(t, start.Add(3*time.Second), got.final.FinishedAt.UTC())
		require.Equal(t, []lifecycle.WorkerSnapshot{got.final}, got.snapshot,
			"Finished ran before Snapshot reported the final record")

		joined := make(chan error, 1)
		go func() { joined <- workers.Wait(t.Context()) }()
		synctest.Wait()
		require.Empty(t, joined, "Wait returned before the failure was written to the log")
		select {
		case <-workers.Failure():
			require.Fail(t, "Failure was closed before the failure was written to the log")
		default:
		}

		close(written)
		require.NoError(t, <-joined)
		require.Contains(t, logs.String(), `msg="worker failed" worker=sync error="remote rejected the push"`)
		require.ErrorIs(t, workers.Err(), rejected)
	})
}

// Finished runs on a goroutine the group owns, so Wait joins it. A worker
// whose Finished has not returned is named, although its record is final.
func TestWaitNamesWorkerWhoseFinishedHasNotReturned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := lifecycle.NewWorkers()
		release := make(chan struct{})
		require.True(t, workers.Add(lifecycle.Worker{
			Name:     "probe",
			Run:      func() error { return nil },
			Finished: func(lifecycle.WorkerSnapshot) { <-release },
		}))
		// Let the worker return before the group begins to stop.
		synctest.Wait()

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		err := workers.Wait(ctx)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "workers did not stop: probe:")
		require.Equal(t, map[string]lifecycle.WorkerState{"probe": lifecycle.WorkerCompleted}, states(workers.Snapshot()))
		close(release)
		require.NoError(t, workers.Wait(t.Context()))
	})
}

// A host's waiters must be released for a worker that never ran, too.
func TestFinishedRunsForHeldWorkerTheGroupDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := lifecycle.NewWorkers()
		workers.Hold()
		ran := false
		var finals []lifecycle.WorkerSnapshot
		require.True(t, workers.Add(lifecycle.Worker{
			Name:      "request:1",
			Run:       func() error { ran = true; return nil },
			Transient: true,
			Finished:  func(final lifecycle.WorkerSnapshot) { finals = append(finals, final) },
		}))
		time.Sleep(2 * time.Second)

		require.NoError(t, workers.Wait(t.Context()))

		require.False(t, ran)
		require.Len(t, finals, 1)
		require.Equal(t, lifecycle.WorkerCancelled, finals[0].State)
		require.Zero(t, finals[0].StartedAt)
		require.Equal(t, time.Date(2000, time.January, 1, 0, 0, 2, 0, time.UTC), finals[0].FinishedAt.UTC())
		require.Empty(t, workers.Snapshot(), "a transient worker kept its record after the group dropped it")
	})
}

func TestPanicInFinishedIsLoggedAndTheWorkerIsStillJoined(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		workers := lifecycle.NewWorkers()
		workers.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
		require.True(t, workers.Add(lifecycle.Worker{
			Name:     "probe",
			Run:      func() error { return nil },
			Finished: func(lifecycle.WorkerSnapshot) { panic("assignment to entry in nil map") },
		}))
		// Let the worker return before the group begins to stop.
		synctest.Wait()

		require.NoError(t, workers.Wait(t.Context()), "a worker whose Finished panicked was never joined")

		require.Contains(t, logs.String(), `msg="worker's Finished panicked" worker=probe panic="assignment to entry in nil map"`)
		require.Contains(t, logs.String(), "TestPanicInFinishedIsLoggedAndTheWorkerIsStillJoined",
			"the log must carry the stack of the panic")
		require.Equal(t, map[string]lifecycle.WorkerState{"probe": lifecycle.WorkerCompleted}, states(workers.Snapshot()))
	})
}

// Finished for a worker that never ran may use what the next stop hook
// closes, so every Wait must hold until it returns, and a Wait that runs out
// of time must say which worker it is waiting for.
func TestEveryWaitJoinsFinishedOfHeldWorkerTheGroupDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := lifecycle.NewWorkers()
		workers.Hold()
		release := make(chan struct{})
		require.True(t, workers.Add(lifecycle.Worker{
			Name:     "request:1",
			Run:      func() error { return nil },
			Finished: func(lifecycle.WorkerSnapshot) { <-release },
		}))

		joined := make(chan error, 2)
		for range 2 {
			go func() { joined <- workers.Wait(t.Context()) }()
		}
		synctest.Wait()
		require.Empty(t, joined, "a Wait returned while Finished was still running")

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		err := workers.Wait(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "workers did not stop: request:1:")

		close(release)
		require.NoError(t, <-joined)
		require.NoError(t, <-joined)
	})
}

// A test's Finished that fails an assertion exits its goroutine. The other
// workers' hosts must still be told, and Wait must still return.
func TestFinishedThatExitsItsGoroutineSkipsNoOtherWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := lifecycle.NewWorkers()
		workers.Hold()
		told := make(chan string, 2)
		for _, name := range []string{"request:1", "request:2"} {
			require.True(t, workers.Add(lifecycle.Worker{
				Name: name,
				Run:  func() error { return nil },
				Finished: func(final lifecycle.WorkerSnapshot) {
					told <- final.Name
					runtime.Goexit()
				},
			}))
		}

		require.NoError(t, workers.Wait(t.Context()))

		require.ElementsMatch(t, []string{"request:1", "request:2"}, []string{<-told, <-told})
	})
}
