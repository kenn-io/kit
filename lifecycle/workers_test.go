package lifecycle_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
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
		storeClosed := false

		app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) {
			lc.Append(fx.Hook{OnStop: func(context.Context) error {
				storeClosed = true
				return nil
			}})
			workers.Attach(lc)
		}))
		require.NoError(t, err)
		require.NoError(t, app.Start(t.Context()))

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		err = app.Stop(ctx)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "workers did not stop: github-sync:")
		require.False(t, storeClosed, "the store closed under a worker that was still running")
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
