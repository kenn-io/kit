package embedserver

// llamaLibrary is llama.cpp's macOS arm64 build, staged beside ONNX Runtime
// with ggml. ggml links its Metal backend, which runs on every Apple silicon
// GPU. Intel Macs keep ONNX Runtime: llama.cpp ships no Metal build for them.
const (
	llamaLibrary = "libllama.1.dylib"
	llamaBackend = "Metal"
	llamaRegName = "MTL"
)

// llamaBatchTokens packs inputs into calls of at most this many tokens. On
// an M5 Max, attention over larger packed calls cost more than it saved.
const llamaBatchTokens = 1024
