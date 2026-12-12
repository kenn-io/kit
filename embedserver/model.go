package embedserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"go.kenn.io/kit/internal/embedassets"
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
	// serial runs a runtime that cannot batch one input at a time.
	serial sync.Mutex
}

func newModel(r textRuntime) *model {
	m := &model{runtime: r}
	if m.batchTokens() > 0 {
		// Batches hold inputs from several requests, so no single request's
		// cancellation may stop them; Close waits for running batches instead.
		m.batches = newBatcher(context.Background(), modelBatchAdapter{m})
	}
	return m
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

func loadModel(ctx context.Context, dir, library string) (engine, error) {
	probe, err := probeHostGPU(ctx, library)
	if err != nil {
		return nil, err
	}
	env := defaultEngineEnv(dir, library, probe, io.Discard)
	env.defaultModel = os.Getenv(embedassets.EnvDefaultModel)
	return openTextModelWithEnv(ctx, env)
}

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
		resolved, err := resolveTextModelPath(ctx, library, env.defaultModel, env.modelName, env.offline, env.resolveHF)
		if err != nil {
			return nil, err
		}
		env.modelFile = resolved
	}
	r, err := openTextRuntime(ctx, env)
	if err != nil {
		return nil, err
	}
	return newModel(r), nil
}

func (m *model) Close() error {
	if m.batches != nil {
		m.batches.close()
	}
	return m.runtime.Close()
}

func (m *model) dimensions() int {
	return m.runtime.dimensions()
}

func (m *model) isCPU() bool {
	return m.runtime.isCPU()
}

func (m *model) tokenize(ctx context.Context, text string) ([]int, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return m.runtime.tokenize(text)
}

// inferBatch returns one pooled vector per input, in order.
func (m *model) inferBatch(ctx context.Context, ids [][]int) ([][]float32, error) {
	if b, ok := m.runtime.(batchRuntime); ok {
		return b.inferBatch(ctx, ids)
	}
	m.serial.Lock()
	defer m.serial.Unlock()
	out := make([][]float32, len(ids))
	for i := range ids {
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
	m.serial.Lock()
	defer m.serial.Unlock()
	vector, err := m.runtime.infer(ctx, ids)
	return vector, len(ids), err
}

func (m *model) embedAll(ctx context.Context, inputs []string) ([][]float32, []int, error) {
	tokens := make([]int, len(inputs))
	ids := make([][]int, len(inputs))
	for i, text := range inputs {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		encoded, err := m.runtime.tokenize(text)
		if err != nil {
			return nil, nil, err
		}
		ids[i], tokens[i] = encoded, len(encoded)
	}
	if m.batches != nil {
		vectors, err := m.batches.embed(ctx, ids)
		return vectors, tokens, err
	}
	vectors := make([][]float32, len(inputs))
	for i, seq := range ids {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		m.serial.Lock()
		v, err := m.runtime.infer(ctx, seq)
		m.serial.Unlock()
		if err != nil {
			return nil, nil, err
		}
		vectors[i] = v
	}
	return vectors, tokens, nil
}
