package embedserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"go.kenn.io/kit/internal/embedassets"
)

type engine interface {
	embed(context.Context, string) ([]float32, int, error)
	Close() error
}

// textRuntime encodes token IDs and returns the mean of the last hidden state.
type textRuntime interface {
	infer(context.Context, []int) ([]float32, error)
	placement() string
	Close() error
}

// batchRuntime runs several inputs in one native call and is safe for
// concurrent calls.
type batchRuntime interface {
	inferBatch(context.Context, [][]int) ([][]float32, error)
	// batchTokens is the token budget for one call.
	batchTokens() int
}

type model struct {
	runtime   textRuntime
	tokenizer *tokenizer
	// serial runs a runtime that cannot batch one input at a time.
	serial sync.Mutex
}

func loadModel(ctx context.Context, dir, library string) (engine, error) {
	return openTextModelContext(ctx, dir, library)
}

// openTextModel is the lazy loader callback; its lifetime is owned by models.
func openTextModel(dir, library string) (*model, error) {
	return openTextModelContext(context.Background(), dir, library)
}

func openTextModelContext(ctx context.Context, dir, library string) (*model, error) {
	library, err := filepath.Abs(library)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(library); err != nil {
		return nil, fmt.Errorf("ONNX Runtime library: %w", err)
	}
	cached, err := embedassets.InstalledModel(dir, embedassets.TextModel)
	if err != nil {
		return nil, err
	}
	t, err := loadTokenizer(filepath.Join(cached, "tokenizer.json"))
	if err != nil {
		return nil, err
	}
	r, err := openTextORTContext(ctx, library, filepath.Join(cached, "model.onnx"))
	if err != nil {
		return nil, err
	}
	return &model{runtime: r, tokenizer: t}, nil
}
func (m *model) Close() error { return m.runtime.Close() }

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
	ids := m.tokenizer.encode(text)
	vector, err := m.runtime.infer(ctx, ids)
	return vector, len(ids), err
}
