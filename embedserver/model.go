package embedserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/kit/internal/embedassets"
)

type engine interface {
	embed(context.Context, string) ([]float32, int, error)
	Close() error
}

// textRuntime encodes token IDs and returns the mean of the last hidden state.
type textRuntime interface {
	infer(context.Context, []int) ([]float32, error)
	// placement names the device that runs the model, and on the CPU why no
	// GPU could.
	placement() string
	Close() error
}

type model struct {
	runtime   textRuntime
	tokenizer *tokenizer
}

func loadModel(_ context.Context, dir, library string) (engine, error) {
	return openTextModel(dir, library)
}

func openTextModel(dir, library string) (*model, error) {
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
	r, err := openTextRuntime(dir, cached, library)
	if err != nil {
		return nil, err
	}
	return &model{r, t}, nil
}
func (m *model) Close() error { return m.runtime.Close() }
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

func openCPUText(model, library string, reason error) (*cpuText, error) {
	o, err := openORT(library, filepath.Join(model, "model.onnx"))
	if err != nil {
		return nil, err
	}
	return &cpuText{o, reason}, nil
}

func (c *cpuText) placement() string {
	if c.reason == nil {
		return "CPU (ONNX Runtime)"
	}
	return fmt.Sprintf("CPU (ONNX Runtime) because no GPU could run it: %v", c.reason)
}
