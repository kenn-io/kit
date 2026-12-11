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
// data dir and listen address. It runs inference at background priority on one
// core, or on the count in the cpu-cores file in the shared embeddings
// directory, read at startup whatever -data-dir says. It accepts any number
// of inputs and sends Kit-Batch-Items: 1 on /v1/embed and /v1/embeddings, so
// Kit clients send one input per request.
// ONNX Runtime must provide API 23 or newer, tested with 1.23.2. The caller installs that library beside the
// executable or supplies Options.Library.
// The -listen, -data-dir, and -library flags override those defaults.
// Install models with embedlocal before inference. The server loads installed
// models on demand and makes no network requests.
package embedserver
