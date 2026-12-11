// Package embedserver serves nomic-embed-text v1.5 and AuraFace-v1 on loopback.
// Text callers supply role prefixes. The built-in model truncates text at
// 2,048 WordPiece tokens including CLS and SEP on both /v1/embed and
// /v1/embeddings. Handler serves the Kit request at paths ending in /embed
// and OpenAI text requests at paths ending in /embeddings, both from one
// embedclient.Backend. Proxy serves the same contract on an application
// listener for authorized callers pinned to one model. An optional cache keys
// validated vectors by scope, vector identity, role, and SHA-256 of text as sent;
// lookups are charged to the request limiter and require a nonblank scope.
// kennembed serves /v1/embed through Handler and keeps its own /v1/embeddings
// handler and usage
// response. The HTTP contract is at
// https://github.com/kenn-io/kit/blob/main/docs/embedding-http.md.
// Indexed float or base64 float32 vectors use mean pooling and L2
// normalization after selecting the requested dimensions.
//
// Serve prints its ready URL to stderr. Cancellation closes connections and waits
// for active inference before releasing native resources and removing its record.
// kennembed runs in the foreground until Ctrl-C or SIGTERM with the default
// data dir and listen address. ONNX Runtime must provide API 24 or newer,
// tested with 1.32.0. The caller installs that library beside the executable
// or supplies Options.Library. On bare-metal NVIDIA RTX GPUs (CC 8.6, 8.9, 12+)
// with a verified TensorRT RTX pack, ONNX Runtime accelerates text and faces.
// On other NVIDIA GPUs and WSL2 with a verified llama.cpp CUDA pack, llama.cpp
// runs text on CUDA and ONNX Runtime runs faces on the CPU. On Linux, Windows
// x64, and Apple silicon, llama.cpp and ggml staged beside the server run the
// text model on a Vulkan or Metal GPU, and ONNX Runtime runs it on the CPU when
// no GPU can. On macOS, ONNX Runtime runs the face models through CoreML.
// The -listen, -data-dir, and -library flags override those defaults.
// Install models with embedlocal before inference. The server loads installed
// models on demand and makes no network requests.
package embedserver
