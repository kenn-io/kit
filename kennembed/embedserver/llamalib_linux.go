package embedserver

// llamaLibrary is llama.cpp, staged beside ONNX Runtime with ggml and its
// backends. ggml loads its Vulkan backend through the system Vulkan loader, so
// one build drives AMD, NVIDIA, and Intel GPUs.
const (
	llamaLibrary = "libllama.so.1"
	llamaBackend = "Vulkan"
	llamaRegName = "Vulkan"
)

// llamaBatchTokens packs inputs into calls of at most this many tokens. On
// an AMD Radeon 8060S, larger packed calls spilled out of the GPU's cache and
// ran slower.
const llamaBatchTokens = 1536
