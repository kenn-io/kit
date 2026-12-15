package admission_test

import (
	"context"
	"math"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/admission"
)

func TestStagedAdmission(t *testing.T) {
	limits := admission.Weights{"requests": 2, "inputs": 4, "tokens": 10}
	p, err := admission.New(limits)
	require.NoError(t, err)
	limits["requests"] = 99
	first, err := p.Try(admission.Weights{"requests": 1})
	require.NoError(t, err)
	require.NoError(t, first.Grow(admission.Weights{"inputs": 3}))
	require.NoError(t, first.Grow(admission.Weights{"tokens": 7}))
	next, err := p.Try(admission.Weights{"requests": 1, "tokens": 2})
	require.NoError(t, err)
	_, err = p.Try(admission.Weights{"requests": 1})
	require.ErrorIs(t, err, admission.ErrBusy)
	require.ErrorIs(t, next.Grow(admission.Weights{"inputs": 2, "tokens": 1}), admission.ErrBusy)
	require.ErrorIs(t, next.Grow(admission.Weights{"inputs": 2, "tokens": 9}), admission.ErrTooLarge)
	_, err = p.Acquire(t.Context(), admission.Weights{"requests": 1, "inputs": 5})
	require.ErrorIs(t, err, admission.ErrTooLarge)
	snapshot := p.Snapshot()
	snapshot["inputs"] = 0
	assert.Equal(t, admission.Weights{"requests": 2, "inputs": 3, "tokens": 9}, p.Snapshot())
	copied := *first
	first.Release()
	copied.Release()
	require.ErrorIs(t, copied.Grow(admission.Weights{"tokens": 1}), admission.ErrReleased)
	require.NoError(t, next.Grow(admission.Weights{"inputs": 4, "tokens": 8}))
	assert.Equal(t, admission.Weights{"requests": 1, "inputs": 4, "tokens": 10}, p.Snapshot())
	next.Release()
	assert.Equal(t, admission.Weights{"requests": 0, "inputs": 0, "tokens": 0}, p.Snapshot())
}

func TestValidationAndOverflow(t *testing.T) {
	for _, limits := range []admission.Weights{nil, {"": 1}, {"n": -1}} {
		_, err := admission.New(limits)
		require.Error(t, err)
	}
	p, err := admission.New(admission.Weights{"n": 0})
	require.NoError(t, err)
	for _, w := range []admission.Weights{{"n": -1}, {"missing": 1}} {
		_, err = p.Try(w)
		require.Error(t, err)
	}
	r, err := p.Try(admission.Weights{"n": math.MaxInt})
	require.NoError(t, err)
	require.ErrorIs(t, r.Grow(admission.Weights{"n": 1}), admission.ErrTooLarge)
	_, err = p.Try(admission.Weights{"n": 1})
	require.ErrorIs(t, err, admission.ErrBusy)
	assert.Equal(t, math.MaxInt, p.Snapshot()["n"])
	r.Release()
	assert.Zero(t, p.Snapshot()["n"])
}

func TestQueuedReservations(t *testing.T) {
	for _, action := range []string{"release", "cancel"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				all := admission.Weights{"workers": 2, "bytes": 10}
				small := admission.Weights{"workers": 1, "bytes": 1}
				p, err := admission.New(all)
				require.NoError(t, err)
				held, err := p.Try(small)
				require.NoError(t, err)

				type result struct {
					r   *admission.Reservation
					err error
				}
				queue := func(ctx context.Context, w admission.Weights) <-chan result {
					done := make(chan result, 1)
					go func() {
						r, err := p.Acquire(ctx, w)
						done <- result{r, err}
					}()
					synctest.Wait()
					return done
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				large := queue(ctx, all)
				_, err = p.Try(small)
				require.ErrorIs(t, err, admission.ErrBusy)
				require.ErrorIs(t, held.Grow(small), admission.ErrBusy)
				_, err = p.Acquire(t.Context(), admission.Weights{"bytes": 11})
				require.ErrorIs(t, err, admission.ErrTooLarge)
				next := queue(t.Context(), small)
				assert.Empty(t, next)
				assert.Equal(t, small, p.Snapshot())

				if action == "cancel" {
					// Removing the front waiter must let the next one in without a release.
					cancel()
					require.ErrorIs(t, (<-large).err, context.Canceled)
					defer held.Release()
				} else {
					held.Release()
					first := <-large
					require.NoError(t, first.err)
					assert.Equal(t, all, p.Snapshot())
					assert.Empty(t, next)
					first.r.Release()
				}
				last := <-next
				require.NoError(t, last.err)
				last.r.Release()
			})
		})
	}
}

func TestCancelAndDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		unit := admission.Weights{"workers": 1}
		p, err := admission.New(unit)
		require.NoError(t, err)
		held, err := p.Acquire(t.Context(), unit)
		require.NoError(t, err)
		wait := func(ctx context.Context) <-chan error {
			done := make(chan error, 1)
			go func() {
				r, err := p.Acquire(ctx, unit)
				if err == nil {
					r.Release()
				}
				done <- err
			}()
			synctest.Wait()
			return done
		}
		ctx, cancel := context.WithCancel(t.Context())
		pending := wait(ctx)
		cancel()
		// Release can grant the reservation before the canceled waiter runs.
		held.Release()
		require.ErrorIs(t, <-pending, context.Canceled)
		assert.Zero(t, p.Snapshot()["workers"])
		held, err = p.Try(unit)
		require.NoError(t, err)
		ready := wait(t.Context())
		held.Release()
		require.NoError(t, <-ready)
		held, err = p.Try(unit)
		require.NoError(t, err)
		rejected := wait(t.Context())
		require.ErrorIs(t, p.Close(ctx), context.Canceled)
		require.ErrorIs(t, <-rejected, admission.ErrClosed)
		_, err = p.Try(unit)
		require.ErrorIs(t, err, admission.ErrClosed)
		require.ErrorIs(t, held.Grow(unit), admission.ErrClosed)
		drained := make(chan error, 1)
		go func() { drained <- p.Close(t.Context()) }()
		synctest.Wait()
		assert.Empty(t, drained)
		held.Release()
		require.NoError(t, <-drained)
		assert.Zero(t, p.Snapshot()["workers"])
	})
}

func TestConcurrentReservations(t *testing.T) {
	limits := admission.Weights{"workers": 4, "bytes": 12}
	p, err := admission.New(limits)
	require.NoError(t, err)
	const workers = 40
	failed := make(chan error, workers)
	var group sync.WaitGroup
	for range workers {
		group.Go(func() {
			r, err := p.Acquire(t.Context(), admission.Weights{"workers": 1, "bytes": 3})
			if err != nil {
				failed <- err
				return
			}
			s := p.Snapshot()
			assert.Equal(t, s["workers"]*3, s["bytes"])
			assert.Positive(t, s["workers"])
			assert.LessOrEqual(t, s["workers"], limits["workers"])
			group.Go(r.Release)
			r.Release()
		})
	}
	group.Wait()
	close(failed)
	for err := range failed {
		require.NoError(t, err)
	}
	require.NoError(t, p.Close(t.Context()))
	assert.Equal(t, admission.Weights{"workers": 0, "bytes": 0}, p.Snapshot())
}
