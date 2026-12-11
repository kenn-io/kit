# Embedserver invariants

- Keep the pinned assets, tokenizer, and Ollama parity fixture in sync.
- The ONNX Runtime table indices require a runtime providing API 23 or newer, tested with 1.23.2.
- Under a CPU limit, intra-op threads are the smaller of GOMAXPROCS and the process's own cgroup CPU quota; otherwise use the ONNX Runtime default. A mounted quota that cannot be read or parsed fails model load.
- Serve sends `Kit-Batch-Items: 1` on `/v1/embed` and `/v1/embeddings` and accepts any number of inputs; no route caps the input count.
- Serve's ping service name stays `kit-embed`; embedclient repeats it to identify kennembed.
- On shutdown, close HTTP connections, wait for inference, then close the model and remove its runtime record.
- Hold the kit-embed owner lock from before model load until runtime record removal.
- Decode requests as leniently as Ollama: replace invalid UTF-8 and lone surrogates with U+FFFD and keep the last duplicate member.
- Take the inference gate per input, so other requests run between batch items.
- Proxy authorizes before reading the capped body and charges the principal request limiter for admitted `/embed` and `/lookup` requests only after admission passes; never expose authorization errors. Reject model, dimension, role, and principal limits before calling the backend. Serve remains loopback-only.
- Refused requests can consume body-reading and parsing work without charging the request limiter. Apps that need an earlier throttle add it in Authorize or on their listener.
- Cache keys use (scope, vector identity, role, SHA-256 of text as sent). A cache requires a nonblank principal scope; only validated vectors are stored or returned, and lookup charges the request limiter. The cache fills after a completed embed, so simultaneous cold requests for the same key can each call the provider once.
