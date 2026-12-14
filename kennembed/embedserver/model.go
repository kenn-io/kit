package embedserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

type engine interface {
	embed(context.Context, string) ([]float32, int, error)
	Close() error
}

// textRuntime tokenizes text with the model's own vocabulary and returns
// sequence-pooled embeddings from llama.cpp.
type textRuntime interface {
	tokenize(string) ([]int, error)
	infer(context.Context, []int) ([]float32, error)
	dimensions() int
	isCPU() bool
	// placement names the device that runs the model, and on the CPU why no
	// GPU could.
	placement() string
	Close() error
}

// batchRuntime runs several inputs in one native call and is safe for
// concurrent calls.
type batchRuntime interface {
	inferBatch(context.Context, [][]int) ([][]float32, error)
	// batchTokens is the token budget for one call; zero disables batching.
	batchTokens() int
}

type model struct {
	runtime textRuntime
	// batches shares one cross-request batching queue for this model when its
	// runtime supports batching; nil for CPU or non-batching runtimes.
	batches *batcher
	// serial runs a runtime that cannot batch one input at a time. It is a
	// one-slot channel semaphore so waiting callers honor ctx cancellation
	// and Close.
	serial chan struct{}

	// opMu guards closed and active native operations (tokenization, CPU
	// inference, and batched calls) so Close rejects new calls, waits for
	// active ones to finish, and only then frees runtime.
	opMu      sync.Mutex
	closed    bool
	closedCh  chan struct{}
	active    int
	idle      *sync.Cond
	closeOnce sync.Once
	closeErr  error
}

func newModel(r textRuntime) *model {
	m := &model{
		runtime:  r,
		serial:   make(chan struct{}, 1),
		closedCh: make(chan struct{}),
	}
	m.idle = sync.NewCond(&m.opMu)
	if m.batchTokens() > 0 {
		// Batches hold inputs from several requests, so no single request's
		// cancellation may stop them; Close waits for running batches instead.
		m.batches = newBatcher(context.Background(), modelBatchAdapter{m})
	}
	return m
}

func (m *model) beginOp() error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.closed {
		return errModelsClosed
	}
	m.active++
	return nil
}

func (m *model) endOp() {
	m.opMu.Lock()
	m.active--
	if m.active == 0 && m.closed {
		m.idle.Broadcast()
	}
	m.opMu.Unlock()
}

func (m *model) isClosed() bool {
	select {
	case <-m.closedCh:
		return true
	default:
		return false
	}
}

func (m *model) acquireSerial(ctx context.Context) error {
	if m.isClosed() {
		return errModelsClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case m.serial <- struct{}{}:
		if m.isClosed() {
			<-m.serial
			return errModelsClosed
		}
		if err := ctx.Err(); err != nil {
			<-m.serial
			return err
		}
		return nil
	case <-m.closedCh:
		return errModelsClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

type modelBatchAdapter struct{ m *model }

func (a modelBatchAdapter) embed(ctx context.Context, text string) ([]float32, int, error) {
	return a.m.embed(ctx, text)
}

func (a modelBatchAdapter) tokenize(ctx context.Context, text string) ([]int, error) {
	return a.m.tokenize(ctx, text)
}

func (a modelBatchAdapter) embedBatch(ctx context.Context, ids [][]int) ([][]float32, error) {
	return a.m.inferBatch(ctx, ids)
}

func (a modelBatchAdapter) batchTokens() int { return a.m.batchTokens() }
func (a modelBatchAdapter) Close() error     { return a.m.Close() }

func openTextModelWithEnv(ctx context.Context, env engineEnv) (*model, error) {
	library, err := filepath.Abs(env.library)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(library); err != nil {
		return nil, fmt.Errorf("native runtime library: %w", err)
	}
	env.library = library
	if env.modelFile == "" {
		resolved, err := resolveTextModelPath(ctx, library, env.modelName, env.offline, env.resolveHF)
		if err != nil {
			return nil, err
		}
		env.modelFile = resolved
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, err := openTextRuntime(ctx, env)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = r.Close()
		return nil, err
	}
	return newModel(r), nil
}

func (m *model) Close() error {
	m.closeOnce.Do(func() {
		m.opMu.Lock()
		m.closed = true
		close(m.closedCh)
		m.opMu.Unlock()

		if m.batches != nil {
			m.batches.close()
		}

		m.opMu.Lock()
		for m.active > 0 {
			m.idle.Wait()
		}
		m.opMu.Unlock()

		m.closeErr = m.runtime.Close()
	})
	return m.closeErr
}

func (m *model) dimensions() int {
	return m.runtime.dimensions()
}

func (m *model) isCPU() bool {
	return m.runtime.isCPU()
}

func (m *model) tokenize(ctx context.Context, text string) ([]int, error) {
	if err := m.beginOp(); err != nil {
		return nil, err
	}
	defer m.endOp()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return m.runtime.tokenize(text)
}

func (m *model) batchItemsHint(string) int {
	if m.isCPU() {
		return 1
	}
	return 0
}

// inferBatch returns one pooled vector per input, in order.
func (m *model) inferBatch(ctx context.Context, ids [][]int) ([][]float32, error) {
	if err := m.beginOp(); err != nil {
		return nil, err
	}
	defer m.endOp()
	if b, ok := m.runtime.(batchRuntime); ok {
		return b.inferBatch(ctx, ids)
	}
	if err := m.acquireSerial(ctx); err != nil {
		return nil, err
	}
	defer func() { <-m.serial }()
	out := make([][]float32, len(ids))
	for i := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if m.isClosed() {
			return nil, errModelsClosed
		}
		v, err := m.runtime.infer(ctx, ids[i])
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// batchTokens is zero for runtimes that run one input per call.
func (m *model) batchTokens() int {
	if b, ok := m.runtime.(batchRuntime); ok {
		return b.batchTokens()
	}
	return 0
}

func (m *model) embed(ctx context.Context, text string) ([]float32, int, error) {
	if err := m.beginOp(); err != nil {
		return nil, 0, err
	}
	defer m.endOp()
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	ids, err := m.runtime.tokenize(text)
	if err != nil {
		return nil, 0, err
	}
	if m.batches != nil {
		out, err := m.batches.embed(ctx, [][]int{ids})
		if err != nil {
			return nil, 0, err
		}
		if len(out) != 1 {
			return nil, 0, errors.New("embedding batch returned unexpected count")
		}
		return out[0], len(ids), nil
	}
	if err := m.acquireSerial(ctx); err != nil {
		return nil, 0, err
	}
	defer func() { <-m.serial }()
	vector, err := m.runtime.infer(ctx, ids)
	return vector, len(ids), err
}

func (m *model) embedAll(ctx context.Context, inputs []string) ([][]float32, []int, error) {
	if err := m.beginOp(); err != nil {
		return nil, nil, err
	}
	defer m.endOp()
	ids, tokens, err := m.tokenizeAll(ctx, inputs)
	if err != nil {
		return nil, nil, err
	}
	if m.batches != nil {
		vectors, err := m.batches.embed(ctx, ids)
		return vectors, tokens, err
	}
	vectors := make([][]float32, len(inputs))
	for i, seq := range ids {
		if err := m.acquireSerial(ctx); err != nil {
			return nil, nil, err
		}
		v, err := m.runtime.infer(ctx, seq)
		<-m.serial
		if err != nil {
			return nil, nil, err
		}
		vectors[i] = v
	}
	return vectors, tokens, nil
}

func (m *model) tokenizeAll(ctx context.Context, inputs []string) ([][]int, []int, error) {
	tokens := make([]int, len(inputs))
	ids := make([][]int, len(inputs))
	total, limit := 0, 0
	var busy error
	if r, ok := ctx.Value(reservationKey{}).(*reservation); ok {
		limit = r.server.limits.MaxPendingTokens
		// With a token cap, only one request at a time can hold a partial
		// reservation. Two batches that each fit cannot starve each other.
		if limit > 0 {
			if err := r.server.tokenizing.acquire(ctx); err != nil {
				return nil, nil, err
			}
			defer r.server.tokenizing.release()
		}
	}
	for i, text := range inputs {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if m.isClosed() {
			return nil, nil, errModelsClosed
		}
		encoded, err := m.runtime.tokenize(text)
		if err != nil {
			return nil, nil, err
		}
		total += len(encoded)
		if limit > 0 && total > limit {
			return nil, nil, errTooLarge
		}
		// After contention, count remaining inputs without retaining more
		// IDs so a permanent size error still takes precedence over a retry.
		if busy == nil {
			busy = reserve(ctx, 0, len(encoded))
			if busy == nil {
				ids[i], tokens[i] = encoded, len(encoded)
			}
		}
	}
	return ids, tokens, busy
}
