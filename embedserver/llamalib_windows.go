//go:build windows

package embedserver

// llamaLibrary is llama.cpp's Windows Vulkan build, staged beside ONNX Runtime
// with ggml and its Vulkan and CPU backends.
const (
	llamaLibrary = "llama.dll"
	llamaBackend = "Vulkan"
	llamaRegName = "Vulkan"
)

const llamaBatchTokens = 1536
