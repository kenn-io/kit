//go:build linux || (darwin && arm64)

package embedserver

import (
	"errors"
	"fmt"
	"path/filepath"

	"go.kenn.io/kit/internal/embedassets"
)

// openTextRuntime runs the text model on a GPU through llama.cpp, falling back
// to ONNX Runtime on the CPU when the GPU path cannot load (for example, when
// the optional GGUF model is absent, llama.cpp cannot load, or ggml finds no
// hardware GPU).
func openTextRuntime(dir, model, library string) (textRuntime, error) {
	return openTextRuntimeWith(
		func() (textRuntime, error) { return openGPUText(dir, library) },
		func(reason error) (textRuntime, error) { return openCPUText(model, library, reason) },
	)
}

func openTextRuntimeWith(openGPU func() (textRuntime, error), openCPU func(reason error) (textRuntime, error)) (textRuntime, error) {
	gpu, err := openGPU()
	if err == nil {
		return gpu, nil
	}
	cpu, cpuErr := openCPU(err)
	if cpuErr != nil {
		return nil, errors.Join(cpuErr, err)
	}
	return cpu, nil
}

func openGPUText(dir, library string) (*llamaText, error) {
	gguf, err := embedassets.InstalledAsset(dir, embedassets.TextModel, "model.gguf")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errLlamaUnavailable, err)
	}
	return openLlamaText(filepath.Dir(library), gguf)
}
