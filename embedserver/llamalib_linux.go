package embedserver

// llamaLibrary is llama.cpp, staged beside ONNX Runtime with ggml and its
// backends. ggml loads its Vulkan backend through the system Vulkan loader, so
// one build drives AMD, NVIDIA, and Intel GPUs.
const (
	llamaLibrary = "libllama.so.1"
	llamaBackend = "Vulkan"
)
