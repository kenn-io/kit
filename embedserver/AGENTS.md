# Embedserver invariants

- Keep the pinned assets, tokenizer, and Ollama parity fixture in sync.
- The ONNX Runtime table indices require a runtime providing API 23 or newer, tested with 1.23.2.
- On Linux the text model runs on a GPU through llama.cpp's Vulkan build whenever ggml reports a GPU or integrated GPU, and on ONNX Runtime's CPU provider only when llama.cpp cannot load, finds none, or the optional GGUF model is not installed. Never make the GGUF required: installations without it must keep serving text on the CPU. ggml ignores software Vulkan drivers such as lavapipe. The server logs the device once per model load, with the reason on CPU. On Apple silicon the same rules apply with llama.cpp's Metal build; Intel Macs keep ONNX Runtime on the CPU because llama.cpp ships no Metal build for them. Faces stay on ONNX Runtime: the CPU on Linux, CoreML on macOS.
- `llama.go` hard-codes struct sizes and field offsets from the pinned llama.cpp release's `llama.h`, shared by linux and darwin/arm64: the model and context parameters, `llama_batch`, and `llama_model_tensor_buft_override`. Recompute them from the new headers whenever `stage-onnx.py` changes the release, then run `TestNativeGPUParity` with `KIT_EMBED_TEST_REQUIRE_GPU=1` on a Linux GPU and on Apple silicon.
- llama.cpp loads once per process and stays loaded: ggml registers backends globally, and GPU drivers may not unload.
- On macOS, face models run through ONNX Runtime's CoreML provider: YuNet on all compute units, AuraFace on CPU and GPU only, because the Neural Engine rejects its unbounded batch dimension. A session falls back to the CPU only when CoreML fails to load, and prints one line saying why. Compiled models are not cached on disk.
- Under a CPU limit, intra-op threads are the smaller of GOMAXPROCS and the process's own cgroup CPU quota; otherwise use the ONNX Runtime default. A mounted quota that cannot be read or parsed fails model load.
- On shutdown, close HTTP connections, wait for inference, then close the model and remove its runtime record.
- Hold the kit-embed owner lock from before model load until runtime record removal.
- Decode requests as leniently as Ollama: replace invalid UTF-8 and lone surrogates with U+FFFD and keep the last duplicate member.
- Take the inference gate per input, so other requests run between batch items.
- Proxy authorizes before reading the capped body and charges the principal request limiter for admitted `/embed` and `/lookup` requests only after admission passes; never expose authorization errors. Reject model, dimension, role, and principal limits before calling the backend. Serve remains loopback-only.
- Refused requests can consume body-reading and parsing work without charging the request limiter. Apps that need an earlier throttle add it in Authorize or on their listener.
- Cache keys use (scope, vector identity, role, SHA-256 of text as sent). A cache requires a nonblank principal scope; only validated vectors are stored or returned, and lookup charges the request limiter. The cache fills after a completed embed, so simultaneous cold requests for the same key can each call the provider once.
