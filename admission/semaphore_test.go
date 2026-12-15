package admission_test

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/admission"
)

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
