package embedserver

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// batchFake is a batchEngine whose vectors identify their input: the first
// element is the input's first token ID.
type batchFake struct {
	budget int
	// release, when set, blocks each batch until it receives a value.
	release chan struct{}
	started chan [][]int
	fail    func([][]int) error

	mu      sync.Mutex
	batches [][][]int
	running int
	peak    int
}

func (f *batchFake) embed(context.Context, string) ([]float32, int, error) {
	return nil, 0, errors.New("batchFake embeds only in batches")
}
func (f *batchFake) Close() error { return nil }
func (f *batchFake) tokenize(context.Context, string) ([]int, error) {
	return nil, errors.New("batchFake takes token IDs directly")
}
func (f *batchFake) batchTokens() int { return f.budget }

func (f *batchFake) embedBatch(_ context.Context, ids [][]int) ([][]float32, error) {
	f.mu.Lock()
	f.batches = append(f.batches, ids)
	f.running++
	f.peak = max(f.peak, f.running)
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.running--
		f.mu.Unlock()
	}()
	if f.started != nil {
		f.started <- ids
	}
	if f.release != nil {
		<-f.release
	}
	if f.fail != nil {
		if err := f.fail(ids); err != nil {
			return nil, err
		}
	}
	out := make([][]float32, len(ids))
	for i, seq := range ids {
		out[i] = []float32{float32(seq[0]), float32(len(seq))}
	}
	return out, nil
}

// inputs returns count inputs of the given length whose first tokens start at base.
func inputs(base, count, length int) [][]int {
	out := make([][]int, count)
	for i := range out {
		out[i] = make([]int, length)
		out[i][0] = base + i
	}
	return out
}

func TestBatcherReturnsEachInputsVectorInOrder(t *testing.T) {
	f := &batchFake{budget: 10}
	b := newBatcher(t.Context(), f)
	bases := []int{100, 200, 300}
	outs := make([][][]float32, len(bases))
	errs := make([]error, len(bases))
	var wg sync.WaitGroup
	for j, base := range bases {
		wg.Go(func() { outs[j], errs[j] = b.embed(t.Context(), inputs(base, 7, 3)) })
	}
	wg.Wait()
	b.close()
	for j, base := range bases {
		require.NoError(t, errs[j])
		require.Len(t, outs[j], 7)
		for i, v := range outs[j] {
			assert.Equal(t, []float32{float32(base + i), 3}, v)
		}
	}
	for _, batch := range f.batches {
		tokens := 0
		for _, seq := range batch {
			tokens += len(seq)
		}
		assert.LessOrEqual(t, tokens, 10, "batch %v exceeds the budget", batch)
	}
	assert.LessOrEqual(t, f.peak, batchWorkers)
}

func TestBatcherRunsAnOversizedInputAlone(t *testing.T) {
	f := &batchFake{budget: 4}
	b := newBatcher(t.Context(), f)
	out, err := b.embed(t.Context(), [][]int{make([]int, 9), {7, 0}})
	require.NoError(t, err)
	assert.Equal(t, []float32{7, 2}, out[1])
	b.close()
	for _, batch := range f.batches {
		if len(batch) > 1 {
			for _, seq := range batch {
				assert.NotEqual(t, 9, len(seq), "the 9-token input shared a call")
			}
		}
	}
}

func TestBatcherCapsInputsPerCall(t *testing.T) {
	f := &batchFake{budget: 10_000}
	b := newBatcher(t.Context(), f)
	_, err := b.embed(t.Context(), inputs(0, 3*maxBatchInputs, 1))
	require.NoError(t, err)
	b.close()
	for _, batch := range f.batches {
		assert.LessOrEqual(t, len(batch), maxBatchInputs)
	}
}

// A short request queued behind a large one runs in the next batch, not
// after the large request finishes.
func TestBatcherServesRequestsInTurn(t *testing.T) {
	f := &batchFake{budget: 4, release: make(chan struct{}), started: make(chan [][]int, 64)}
	b := newBatcher(t.Context(), f)
	large := make(chan error, 1)
	go func() {
		_, err := b.embed(t.Context(), inputs(1000, 40, 2))
		large <- err
	}()
	// Both workers start batches of the large request.
	<-f.started
	<-f.started
	small := make(chan []float32, 1)
	go func() {
		out, err := b.embed(t.Context(), inputs(5000, 1, 2))
		assert.NoError(t, err)
		small <- out[0]
	}()
	require.Eventually(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return len(b.pending) == 2
	}, 5*time.Second, time.Millisecond)
	// Finish one batch; the next one must include the short request.
	f.release <- struct{}{}
	next := <-f.started
	found := false
	for _, seq := range next {
		found = found || seq[0] == 5000
	}
	assert.True(t, found, "the short request waited: next batch %v", next)
	go func() {
		for range f.started {
		}
	}()
	close(f.release)
	assert.Equal(t, []float32{5000, 2}, <-small)
	require.NoError(t, <-large)
	b.close()
	close(f.started)
}

// A new request goes ahead of requests that are already being served, however
// many there are.
func TestBatcherServesANewRequestBeforeActiveOnes(t *testing.T) {
	f := &batchFake{budget: 4, release: make(chan struct{}), started: make(chan [][]int, 64)}
	b := newBatcher(t.Context(), f)
	const active = 16
	done := make(chan error, active)
	for j := range active {
		go func() {
			_, err := b.embed(t.Context(), inputs(1000*(j+1), 40, 2))
			done <- err
		}()
	}
	require.Eventually(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return len(b.pending) == active
	}, 5*time.Second, time.Millisecond)
	<-f.started
	<-f.started
	// Finish batches one at a time until every active request has had an input taken.
	served := func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, job := range b.pending {
			if job.next == 0 {
				return false
			}
		}
		return true
	}
	for !served() {
		f.release <- struct{}{}
		<-f.started
	}
	small := make(chan []float32, 1)
	go func() {
		out, err := b.embed(t.Context(), inputs(1, 1, 2))
		assert.NoError(t, err)
		small <- out[0]
	}()
	require.Eventually(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return len(b.pending) == active+1
	}, 5*time.Second, time.Millisecond)
	f.release <- struct{}{}
	next := <-f.started
	found := false
	for _, seq := range next {
		found = found || seq[0] == 1
	}
	assert.True(t, found, "the new request waited behind %d active ones: next batch %v", active, next)
	go func() {
		for range f.started {
		}
	}()
	close(f.release)
	assert.Equal(t, []float32{1, 2}, <-small)
	for range active {
		require.NoError(t, <-done)
	}
	b.close()
	close(f.started)
}

// A new request's first input goes ahead, but after that it takes turns with
// requests that started earlier instead of passing them.
func TestBatcherNewRequestDoesNotPassStartedOnes(t *testing.T) {
	// A budget of 2 tokens with 2-token inputs makes each batch one input.
	b := newBatcher(t.Context(), &batchFake{budget: 2})
	queue := func(base int) {
		ids := inputs(base, 6, 2)
		b.pending = append(b.pending, &batchJob{ids: ids, out: make([][]float32, len(ids)), remaining: len(ids), done: make(chan struct{})})
	}
	take := func(n int) []int {
		var firsts []int
		for range n {
			items := b.takeLocked()
			require.Len(t, items, 1)
			firsts = append(firsts, items[0].job.ids[items[0].index][0])
		}
		return firsts
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	queue(100)
	assert.Equal(t, []int{100, 101, 102}, take(3))
	queue(200)
	assert.Equal(t, []int{200, 103, 201, 104}, take(4))
}

func TestBatcherCancelDropsQueuedInputs(t *testing.T) {
	f := &batchFake{budget: 2, release: make(chan struct{}), started: make(chan [][]int, 64)}
	b := newBatcher(t.Context(), f)
	// Occupy both workers.
	busy := make(chan error, 2)
	for _, base := range []int{100, 200} {
		go func() {
			_, err := b.embed(t.Context(), inputs(base, 1, 2))
			busy <- err
		}()
	}
	<-f.started
	<-f.started
	ctx, cancel := context.WithCancel(t.Context())
	canceled := make(chan error, 1)
	go func() {
		_, err := b.embed(ctx, inputs(900, 5, 2))
		canceled <- err
	}()
	require.Eventually(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return len(b.pending) == 1
	}, 5*time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, <-canceled, context.Canceled)
	close(f.release)
	require.NoError(t, <-busy)
	require.NoError(t, <-busy)
	b.close()
	for _, batch := range f.batches {
		for _, seq := range batch {
			assert.Less(t, seq[0], 900, "a canceled input ran")
		}
	}
}

func TestBatcherFailsOnlyRequestsInTheFailedBatch(t *testing.T) {
	boom := errors.New("native failure")
	f := &batchFake{budget: 2, fail: func(ids [][]int) error {
		if ids[0][0] == 100 {
			return boom
		}
		return nil
	}}
	b := newBatcher(t.Context(), f)
	_, err := b.embed(t.Context(), inputs(100, 1, 2))
	require.ErrorIs(t, err, boom)
	out, err := b.embed(t.Context(), inputs(200, 1, 2))
	require.NoError(t, err)
	assert.Equal(t, []float32{200, 2}, out[0])
	b.close()
}

func TestBatcherCloseWaitsForRunningBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &batchFake{budget: 2, release: make(chan struct{}), started: make(chan [][]int, 1)}
		b := newBatcher(t.Context(), f)
		running := make(chan error, 1)
		go func() {
			_, err := b.embed(t.Context(), inputs(1, 1, 2))
			running <- err
		}()
		<-f.started
		closed := make(chan struct{})
		go func() {
			b.close()
			close(closed)
		}()
		// Every goroutine is now blocked: the batch on release, close on the batch.
		synctest.Wait()
		select {
		case <-closed:
			require.Fail(t, "close returned while a batch was running")
		default:
		}
		close(f.release)
		<-closed
		require.NoError(t, <-running)
		_, err := b.embed(t.Context(), inputs(2, 1, 2))
		require.ErrorIs(t, err, errBatcherClosed)
	})
}

func TestBatcherCloseFailsEveryQueuedRequest(t *testing.T) {
	f := &batchFake{budget: 2, release: make(chan struct{}), started: make(chan [][]int, 64)}
	b := newBatcher(t.Context(), f)
	// Occupy both workers, then queue three more requests.
	for _, base := range []int{100, 200} {
		go func() { _, _ = b.embed(t.Context(), inputs(base, 1, 2)) }()
	}
	<-f.started
	<-f.started
	queued := make(chan error, 3)
	for _, base := range []int{300, 400, 500} {
		go func() {
			_, err := b.embed(t.Context(), inputs(base, 1, 2))
			queued <- err
		}()
	}
	require.Eventually(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return len(b.pending) == 3
	}, 5*time.Second, time.Millisecond)
	closed := make(chan struct{})
	go func() {
		b.close()
		close(closed)
	}()
	var errs []error
	require.Eventually(t, func() bool {
		select {
		case err := <-queued:
			errs = append(errs, err)
		default:
		}
		return len(errs) == 3
	}, 5*time.Second, time.Millisecond, "close left a queued request waiting")
	for _, err := range errs {
		require.ErrorIs(t, err, errBatcherClosed)
	}
	close(f.release)
	<-closed
	for _, batch := range f.batches {
		for _, seq := range batch {
			assert.Less(t, seq[0], 300, "a queued request ran after close")
		}
	}
}

func TestBatcherIgnoresAlreadyCanceledRequests(t *testing.T) {
	f := &batchFake{budget: 4}
	b := newBatcher(t.Context(), f)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := b.embed(ctx, inputs(1, 3, 2))
	require.ErrorIs(t, err, context.Canceled)
	b.close()
	assert.Empty(t, f.batches)
}

// Cancellation racing completion returns either the vectors or the
// cancellation, never an empty success.
func TestBatcherCancelRacingCompletion(t *testing.T) {
	for range 200 {
		ctx, cancel := context.WithCancel(t.Context())
		f := &batchFake{budget: 4, fail: func([][]int) error {
			cancel()
			return nil
		}}
		b := newBatcher(t.Context(), f)
		out, err := b.embed(ctx, inputs(7, 1, 2))
		if err == nil {
			require.Len(t, out, 1)
			require.Equal(t, []float32{7, 2}, out[0])
		} else {
			require.ErrorIs(t, err, context.Canceled)
		}
		b.close()
	}
}
