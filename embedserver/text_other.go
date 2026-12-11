//go:build !linux

package embedserver

// openTextRuntime runs the text model with ONNX Runtime on the CPU.
func openTextRuntime(model, library string) (textRuntime, error) {
	return openCPUText(model, library, nil)
}
