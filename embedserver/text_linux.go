package embedserver

import (
	"errors"
	"path/filepath"
)

// openTextRuntime runs the text model on a GPU through llama.cpp, and with
// ONNX Runtime on the CPU only when llama.cpp cannot load or finds no GPU.
func openTextRuntime(model, library string) (textRuntime, error) {
	gpu, err := openLlamaText(filepath.Dir(library), filepath.Join(model, "model.gguf"))
	if err == nil {
		return gpu, nil
	}
	cpu, cpuErr := openCPUText(model, library, err)
	if cpuErr != nil {
		return nil, errors.Join(cpuErr, err)
	}
	return cpu, nil
}
