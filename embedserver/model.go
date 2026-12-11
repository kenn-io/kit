package embedserver

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"go.kenn.io/kit/internal/embedassets"
)

type engine interface {
	embed(context.Context, string) ([]float32, int, error)
	Close() error
}

// textRuntime encodes token IDs and pools the last hidden state.
type textRuntime interface {
	infer(context.Context, []int) ([]float32, error)
	// placement names the device that runs the model, and on the CPU why no
	// GPU could.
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
	cpu       bool
	// serial runs a runtime that cannot batch one input at a time.
	serial sync.Mutex
}

func isCPUTextRuntime(r textRuntime) bool {
	_, ok := r.(*cpuText)
	return ok
}

func loadModel(ctx context.Context, dir, library string) (engine, error) {
	probe, err := probeHostGPU(ctx, library)
	if err != nil {
		return nil, err
	}
	spec, _ := embedassets.LookupModel(embedassets.TextModel)
	return openTextModelWithEnv(ctx, defaultEngineEnv(dir, library, probe, io.Discard), spec)
}

func openTextModelWithEnv(ctx context.Context, env engineEnv, spec embedassets.ModelSpec) (*model, error) {
	library, err := filepath.Abs(env.library)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(library); err != nil {
		return nil, fmt.Errorf("ONNX Runtime library: %w", err)
	}
	cached, err := embedassets.InstalledModel(env.dir, spec.Name)
	if err != nil {
		return nil, err
	}
	t, err := loadTokenizer(filepath.Join(cached, "tokenizer.json"), spec.Text.MaxTokens)
	if err != nil {
		return nil, err
	}
	env.library = library
	env.modelDir = cached
	env.text = spec.Text
	env.allowedEngines = spec.Engines
	prepareProcessRuntime(env)
	r, err := openTextRuntime(ctx, env)
	if err != nil {
		return nil, err
	}
	return &model{runtime: r, tokenizer: t, cpu: isCPUTextRuntime(r)}, nil
}
func (m *model) Close() error { return m.runtime.Close() }

func (m *model) batchItemsHint() int {
	if m.cpu {
		return 1
	}
	return 0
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
	ids := m.tokenizer.encode(text)
	vector, err := m.runtime.infer(ctx, ids)
	return vector, len(ids), err
}

// cpuText runs the text model with ONNX Runtime on the CPU.
type cpuText struct {
	*ort
	// reason says why no GPU runs the model, or is nil where none is supported.
	reason error
}

func openCPUText(model, library string, reason error, spec *embedassets.TextSpec) (*cpuText, error) {
	o, err := openORT(library, filepath.Join(model, "model.onnx"))
	if err != nil {
		return nil, err
	}
	o.dimensions, o.pooling = spec.Dimensions, spec.Pooling
	return &cpuText{o, reason}, nil
}

func (c *cpuText) placement() string {
	if c.reason == nil {
		return "CPU (ONNX Runtime)"
	}
	// Joined errors and native logs can span lines; keep the notice to one.
	reason := strings.Join(strings.Fields(c.reason.Error()), " ")
	return "CPU (ONNX Runtime) because no GPU could run it: " + reason
}
