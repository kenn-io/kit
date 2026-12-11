//go:build linux || (darwin && arm64)

package embedserver

import (
	"errors"
	"fmt"
	"path/filepath"

	"go.kenn.io/kit/internal/embedassets"
)

// openTextRuntime runs the text model on a GPU through llama.cpp, and with
// ONNX Runtime on the CPU only when the GGUF model is not installed or
// llama.cpp cannot load or finds no GPU.
func openTextRuntime(dir, model, library string) (textRuntime, error) {
	gpu, err := openGPUText(dir, library)
	if err == nil {
		return gpu, nil
	}
	cpu, cpuErr := openCPUText(model, library, err)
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
