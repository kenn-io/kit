package embedserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

// batcher shares one queue across requests. Each native call fills its token
// budget with the first inputs of new requests, then with inputs from started
// requests in turn. A query waits for the batches already running and for new
// requests that arrived before it, not for large requests already being served.
type batcher struct {
	engine batchEngine
	// ctx outlives any single request: a batch holds inputs from several.
	ctx context.Context

	gpu     slots
	stop    chan struct{}
	waiting bool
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
	b := &batcher{engine: e, ctx: ctx, stop: make(chan struct{})}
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
	if !b.closed {
		close(b.stop)
	}
	b.closed = true
	pending := b.pending
	b.pending = nil
	for _, job := range pending {
		b.finishLocked(job, errBatcherClosed)
	}
	for b.running > 0 || b.waiting {
		b.idle.Wait()
	}
}

// Take inputs only after a GPU slot is available. While waiting, canceled
// jobs can leave the queue and a new query can still join the next batch.
func (b *batcher) startLocked() {
	for !b.closed && !b.waiting && b.running < batchWorkers && len(b.pending) > 0 {
		if b.gpu != nil {
			select {
			case b.gpu <- struct{}{}:
			default:
				b.waiting = true
				go b.waitForGPU()
				return
			}
		}
		b.running++
		go b.run(b.takeLocked())
	}
}

func (b *batcher) waitForGPU() {
	select {
	case b.gpu <- struct{}{}:
		b.mu.Lock()
		if b.closed || len(b.pending) == 0 {
			b.gpu.release()
		} else {
			b.running++
			go b.run(b.takeLocked())
		}
	case <-b.stop:
		b.mu.Lock()
	}
	b.waiting = false
	b.startLocked()
	b.idle.Broadcast()
	b.mu.Unlock()
}

// takeLocked forms one batch, one input at a time, skipping requests whose
// next input would exceed the budget. The first input of a request that has
// not started goes first, oldest request first. Otherwise the input comes from
// the front of pending, and the request moves to the back, so requests already
// started take turns. A batch always holds at least one input, however long.
//
// Only a request's first input jumps the queue. Favoring the requests with the
// fewest inputs taken instead let each new array pass arrays that were nearly
// done, and tripled the slowest indexing requests' latency.
func (b *batcher) takeLocked() []batchItem {
	budget := b.engine.batchTokens()
	var items []batchItem
	tokens := 0
	fits := func(job *batchJob) bool {
		return len(items) == 0 || (budget > 0 && tokens+len(job.ids[job.next]) <= budget)
	}
	for len(items) < maxBatchInputs {
		pick := slices.IndexFunc(b.pending, func(job *batchJob) bool { return job.next == 0 && fits(job) })
		if pick < 0 {
			pick = slices.IndexFunc(b.pending, fits)
		}
		if pick < 0 {
			break
		}
		job := b.pending[pick]
		items = append(items, batchItem{job, job.next})
		tokens += len(job.ids[job.next])
		job.next++
		b.pending = slices.Delete(b.pending, pick, pick+1)
		if job.next < len(job.ids) {
			b.pending = append(b.pending, job)
		}
	}
	return items
}

func (b *batcher) run(items []batchItem) {
	ids := make([][]int, len(items))
	for i, item := range items {
		ids[i] = item.job.ids[item.index]
	}
	vectors, err := b.engine.embedBatch(b.ctx, ids)
	b.gpu.release()
	if err == nil && len(vectors) != len(items) {
		err = fmt.Errorf("embedding batch returned %d vectors, want %d", len(vectors), len(items))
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
	// slices.Delete clears the vacated slot, so the queue drops its reference.
	if i := slices.Index(b.pending, job); i >= 0 {
		b.pending = slices.Delete(b.pending, i, i+1)
	}
	close(job.done)
}
