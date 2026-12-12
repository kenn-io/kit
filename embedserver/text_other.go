//go:build !linux && !(darwin && arm64)

package embedserver

// openTextRuntime runs the text model with ONNX Runtime on the CPU.
func openTextRuntime(_, model, library string) (textRuntime, error) {
	return openCPUText(model, library, nil)
}
