//go:build windows && amd64

package embedserver

// llamaLibrary is llama.cpp's Windows Vulkan build, staged beside ONNX Runtime
// with ggml and its Vulkan backend.
const (
	llamaLibrary = "llama.dll"
	llamaBackend = "Vulkan"
	llamaRegName = "Vulkan"
)

const llamaBatchTokens = 1536
