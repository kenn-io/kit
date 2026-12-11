package embedserver

import (
	"context"
	"errors"
	"sync"
)

// batchEngine embeds several tokenized inputs in one native call.
type batchEngine interface {
	engine
	// tokenize loads the text model when needed.
	tokenize(context.Context, string) ([]int, error)
	// embedBatch returns one mean-pooled vector per input, in order.
	embedBatch(context.Context, [][]int) ([][]float32, error)
	// batchTokens is the token budget for one call; zero means one input per call.
	batchTokens() int
}

// maxBatchInputs bounds the inputs in one batch, which llama.cpp needs as
// its maximum sequence count.
const maxBatchInputs = 64

// batchWorkers is how many batches run at once. A second batch lets the CPU
// prepare one call while the GPU runs the other; runtimes that cannot run
// two calls at once serialize them.
const batchWorkers = 2

var errBatcherClosed = errors.New("embedding server is shutting down")

// batcher shares one queue across requests. Each native call takes inputs
// from pending requests in turn, up to the engine's token budget, so a short
// request waits for at most one batch per worker instead of a whole large
// request.
type batcher struct {
	engine batchEngine
	// ctx outlives any single request: a batch holds inputs from several.
	ctx context.Context

	mu      sync.Mutex
	pending []*batchJob
	running int
	closed  bool
	idle    *sync.Cond
}

type batchJob struct {
	ids       [][]int
	next      int
	out       [][]float32
	remaining int
	err       error
	done      chan struct{}
	finished  bool
}

type batchItem struct {
	job   *batchJob
	index int
}

func newBatcher(ctx context.Context, e batchEngine) *batcher {
	b := &batcher{engine: e, ctx: ctx}
	b.idle = sync.NewCond(&b.mu)
	return b
}

// embed returns one vector per input. Canceling ctx abandons the inputs that
// have not started; inputs already in a running batch finish for the others.
func (b *batcher) embed(ctx context.Context, ids [][]int) ([][]float32, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	job := &batchJob{ids: ids, out: make([][]float32, len(ids)), remaining: len(ids), done: make(chan struct{})}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, errBatcherClosed
	}
	if err := ctx.Err(); err != nil {
		b.mu.Unlock()
		return nil, err
	}
	b.pending = append(b.pending, job)
	b.startLocked()
	b.mu.Unlock()
	select {
	case <-job.done:
		return job.out, job.err
	case <-ctx.Done():
		b.mu.Lock()
		b.finishLocked(job, ctx.Err())
		b.mu.Unlock()
		// The job may have completed before the cancellation took effect.
		<-job.done
		return job.out, job.err
	}
}

// close rejects new work, fails queued inputs, and waits for running batches.
func (b *batcher) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	pending := b.pending
	b.pending = nil
	for _, job := range pending {
		b.finishLocked(job, errBatcherClosed)
	}
	for b.running > 0 {
		b.idle.Wait()
	}
}

// startLocked launches workers while slots and queued inputs remain.
func (b *batcher) startLocked() {
	for !b.closed && b.running < batchWorkers && len(b.pending) > 0 {
		items := b.takeLocked()
		if len(items) == 0 {
			return
		}
		b.running++
		go b.run(items)
	}
}

// takeLocked forms one batch: one input from each pending request in turn
// until the next one would exceed the budget. A batch always holds at least
// one input, however long.
func (b *batcher) takeLocked() []batchItem {
	budget := b.engine.batchTokens()
	var items []batchItem
	tokens := 0
	for len(b.pending) > 0 {
		progressed := false
		for i := 0; i < len(b.pending); {
			job := b.pending[i]
			n := len(job.ids[job.next])
			if len(items) == maxBatchInputs {
				break
			}
			if len(items) > 0 && (budget == 0 || tokens+n > budget) {
				i++
				continue
			}
			items = append(items, batchItem{job, job.next})
			tokens += n
			job.next++
			progressed = true
			if job.next == len(job.ids) {
				b.pending = append(b.pending[:i], b.pending[i+1:]...)
			} else {
				i++
			}
			if budget == 0 {
				break
			}
		}
		if !progressed || budget == 0 || len(items) == maxBatchInputs {
			break
		}
	}
	// Rotate so the next batch starts with a different request.
	if len(b.pending) > 1 {
		b.pending = append(b.pending[1:], b.pending[0])
	}
	return items
}

func (b *batcher) run(items []batchItem) {
	ids := make([][]int, len(items))
	for i, item := range items {
		ids[i] = item.job.ids[item.index]
	}
	vectors, err := b.engine.embedBatch(b.ctx, ids)
	if err == nil && len(vectors) != len(items) {
		err = errors.New("embedding batch returned the wrong number of vectors")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, item := range items {
		job := item.job
		if job.finished {
			continue
		}
		if err != nil || i >= len(vectors) {
			b.finishLocked(job, err)
			continue
		}
		job.out[item.index] = vectors[i]
		job.remaining--
		if job.remaining == 0 {
			b.finishLocked(job, nil)
		}
	}
	b.running--
	b.startLocked()
	b.idle.Broadcast()
}

// finishLocked completes job once and drops its queued inputs.
func (b *batcher) finishLocked(job *batchJob, err error) {
	if job.finished {
		return
	}
	job.finished = true
	job.err = err
	if err != nil {
		job.out = nil
	}
	for i, pending := range b.pending {
		if pending == job {
			b.pending = append(b.pending[:i], b.pending[i+1:]...)
			break
		}
	}
	close(job.done)
}
