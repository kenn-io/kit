# Embedserver invariants

- Keep the pinned assets, tokenizer, and Ollama parity fixture in sync.
- The ONNX Runtime table indices require a runtime providing API 23 or newer, tested with 1.23.2 and 1.32.0. Derive a new index with `offsetof(OrtApi, Name)` against the bundled `onnxruntime_c_api.h`; never count entries by hand.
- darwin/arm64 bundles ONNX Runtime 1.32.0 because 1.23.2's CoreML provider rejects float16 nodes on macOS. Other targets bundle 1.23.2, the last release with an Intel macOS build.
- On darwin/arm64 the text model runs only on CoreML. `rewriteRotary` replaces the rotary attention nodes CoreML rejects, and each length in `coreMLLengths` gets a static session with `session.disable_cpu_ep_fallback`, so a rejected node fails the load instead of splitting the graph with CPU round trips. A failed load prints one stderr line with the error and falls back to the CPU session.
- Accelerated sessions use one intra-op thread with spinning disabled; idle ORT workers otherwise spin on every core while CoreML computes.
- Static sessions pad `input_ids` with zeros and a zero attention mask, and pooling averages only the real tokens.
- ORT keys CoreML's compiled-model cache by graph structure, not weights or shapes. Cache directories are `<DataDir>/coreml/<rewritten graph SHA-256 prefix>-ort-<version>/<length>`, and loading removes other entries under `coreml`.
- Under a CPU limit, intra-op threads are the smaller of GOMAXPROCS and the process's own cgroup CPU quota; otherwise use the ONNX Runtime default. A mounted quota that cannot be read or parsed fails model load.
- On shutdown, close HTTP connections, wait for inference, then close the model and remove its runtime record.
- Hold the kit-embed owner lock from before model load until runtime record removal.
- Decode requests as leniently as Ollama: replace invalid UTF-8 and lone surrogates with U+FFFD and keep the last duplicate member.
- Take the inference gate per input, so other requests run between batch items.
- Proxy authorizes before reading the capped body and charges the principal request limiter for admitted `/embed` and `/lookup` requests only after admission passes; never expose authorization errors. Reject model, dimension, role, and principal limits before calling the backend. Serve remains loopback-only.
- Refused requests can consume body-reading and parsing work without charging the request limiter. Apps that need an earlier throttle add it in Authorize or on their listener.
- Cache keys use (scope, vector identity, role, SHA-256 of text as sent). A cache requires a nonblank principal scope; only validated vectors are stored or returned, and lookup charges the request limiter. The cache fills after a completed embed, so simultaneous cold requests for the same key can each call the provider once.
