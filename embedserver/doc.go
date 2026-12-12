// Package embedserver serves text embeddings from any llama.cpp GGUF embedding
// model, and AuraFace-v1 face embeddings, on loopback. Text callers supply role
// prefixes. Each text model's GGUF supplies its tokenizer, pooling and vector
// width; inputs are truncated to the model's training context (capped at
// 32,768 tokens, and at 2,048 for decoder models with non-causal attention). Handler serves the Kit
// request at paths ending in /embed and OpenAI text requests at paths ending in
// /embeddings, both from one embedclient.Backend. Proxy serves the same
// contract on an application listener for authorized callers pinned to one
// model. An optional cache keys validated vectors by scope, vector identity,
// role, and SHA-256 of text as sent; lookups are charged to the request limiter
// and require a nonblank scope. kennembed serves /v1/embed through Handler and
// keeps its own /v1/embeddings handler and usage response. The HTTP contract is
// at https://github.com/kenn-io/kit/blob/main/docs/embedding-http.md. Indexed
// float or base64 float32 vectors are L2-normalized after selecting the
// requested dimensions.
//
// Serve prints its ready URL to stderr. Cancellation closes connections and waits
// for active inference before releasing native resources and removing its record.
// kennembed runs in the foreground until Ctrl-C or SIGTERM. Its settings come
// from --listen, --data-dir, --library and --model, then KENNEMBED_*
// environment variables, then ~/.kenn/kennembed.toml.
//
// At startup kennembed caps GOMAXPROCS to one core, or to the count in the
// cpu-cores file in the shared embeddings directory whatever --data-dir says,
// bounding CPU threads (including faces on the CPU while text runs on a GPU).
// When a text model loads on the CPU rather than a GPU, kennembed lowers its OS
// priority to the background band, and responses for that model send
// Kit-Batch-Items: 1 on /v1/embed and /v1/embeddings, so Kit clients send one
// input per request after the first reply. Models on a GPU keep normal
// priority and send no batch hint.
//
// llama.cpp runs text: on Metal on Apple silicon, on CUDA on NVIDIA GPUs with
// a verified llama.cpp CUDA pack, on Vulkan on other Linux and Windows x64
// GPUs, and on the CPU otherwise. ONNX Runtime 1.32.0 runs the face models:
// through CoreML on macOS, through a verified TensorRT RTX pack on bare-metal
// NVIDIA RTX GPUs (CC 8.6, 8.9, 12+), and on the CPU otherwise. The caller
// installs ONNX Runtime beside the executable or supplies Options.Library.
// Install the server bundle and face models with embedlocal before inference.
// Text models named by Hugging Face reference download on first use through
// llama.cpp's own cache unless LLAMA_ARG_OFFLINE is set; local GGUF files and
// ollama: names load from disk.
package embedserver
