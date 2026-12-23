---
type: Guide
title: "Embedding HTTP contract"
description: "Implement and check a Kit embedding service."
generated: { by: claude-code/claude-opus-5.6, at: "2026-12-23T14:00:12Z" }
---

# Embedding HTTP contract

This is the HTTP form of Kit's embedding request. A service that follows it can embed text, images, and files for any Kit client. You can build one in front of any embedding provider and check it with `embedcheck` before you connect a client.

A service has a base URL ending in `/v1`, such as `https://embed.example.com/v1`. It must serve `POST {base}/embed`. It may also serve OpenAI's text-only `POST {base}/embeddings`. `embedcheck` checks only `/embed`.

## Request

The client sends `POST {base}/embed` with `Content-Type: application/json`. When it has an API key, it sends `Authorization: Bearer <key>`. A general service must accept request bodies of at least 64 MiB, although an authenticated gateway may impose a lower per-caller limit. Kit's own server accepts up to exactly 64 MiB.

```json
{
  "model": "example-model",
  "dimensions": 768,
  "encoding_format": "float",
  "inputs": [
    {"role": "query", "text": "beach at sunset"},
    {"role": "document", "media_type": "image/png", "data": "<base64>"}
  ]
}
```

| Field | Rule |
|---|---|
| `model` | Required. A model name the service serves. |
| `inputs` | Required and nonempty. Each input becomes one vector. A request may mix `query` and `document` inputs. |
| `inputs[].role` | Required. `query` or `document`. |
| `inputs[].text` | Text to embed. It needs at least one character that is not whitespace, a format character, or a control character. |
| `inputs[].media_type` | The media type of `data`, such as `image/png` or `application/pdf`. It must not be blank. |
| `inputs[].data` | The media bytes as standard base64. |
| `dimensions` | Optional. Zero or absent selects the service's default size. Kit clients always send their configured size. |
| `encoding_format` | Optional. `float`, the default, or `base64`. |

Each input carries exactly one payload: `text`, or `media_type` with `data`. An input with both payloads, neither payload, or a media type without data is invalid. An empty string or `null` counts as absent. To embed a photo and its caption, send them as two inputs and store two vectors. Kit clients batch text inputs and send each media input in its own request.

The service sends text as given and must not add a prefix, suffix, or task instruction. A model may truncate text at its input window. A caller that needs its model's role formatting applies it before sending. The role is there for providers that take a task type.

The service decodes JSON leniently: invalid UTF-8 and lone surrogates become U+FFFD, and the last of duplicate members wins.

## Response

A successful response has status 200 and a JSON body:

```json
{"model": "example-model", "data": [{"index": 0, "embedding": [0.12, -0.03]}, {"index": 1, "embedding": [0.08, 0.41]}]}
```

- `data` has exactly one item per input.
- Every item must have an `index`, the zero-based position of its input in `inputs`. Indexes are unique and cover every input. Items may appear in any order.
- `embedding` is a JSON array of numbers for `float`. For `base64`, it is a base64 string of little-endian float32 values.
- Each vector has exactly the requested number of dimensions. Its values are finite float32 values and are not all zero.
- An input gets the same vector with either encoding. Each component may differ by at most `1e-5 + 1e-5 * max(abs(a), abs(b))`.
- An input sent alone and in a batch gets vectors with a cosine similarity of at least 0.999. A GPU rounds differently for different batch sizes.
- Kit ignores the optional `object` and `usage` fields.
- A service may send a `Kit-Batch-Items` header with a positive whole number. Kit clients then send at most that many inputs per request, never more than their own batch setting, until a later reply changes it. Kit reads the header only from successful responses.

## Errors

Every error response has a JSON body:

```json
{"error": {"code": "invalid_request", "message": "invalid request"}}
```

For `input_too_long`, `unsupported_content`, and `model_not_found`, `message` must contain service-authored guidance and must not include a provider response body. These error bodies must fit within 4,096 bytes. Kit clients retain guidance for 413 `input_too_long`, 415 `unsupported_content`, 404 `model_not_found`, and 403 `model_not_found`. They remove non-whitespace controls and Unicode format characters except U+200C, U+200D, and directional isolates U+2066 through U+2069, and collapse whitespace. Kit's handler returns fixed messages; a route in front of it can supply guidance such as when a model will be available after a restart. `Check` verifies guidance for `model_not_found` and `unsupported_content`. A text-only service that returns 415 to the optional media probe must include guidance to pass the check. `Check` does not check `input_too_long`.

Use these statuses and codes. Kit clients classify errors by them. "Retryable" means a Kit client retries when its retry policy allows it. By default, it retries only a rate-limit 429 from a loopback endpoint with `Server: kennembed` and a positive `Retry-After`. The caller’s context bounds the wait. An explicit retry policy overrides this default.

| Status | `code` | When | Kit client |
|---|---|---|---|
| 400 | `invalid_request` | The body is malformed or breaks a request rule, the service cannot serve the requested size, or the service recognizes the provider's rejection as a request or configuration error, such as an unknown model | Configuration error; not retried |
| 400 | `content_policy_violation` | The provider refused an input under its content policy | Input rejected; not retried |
| 401 | `unauthorized` | The gateway did not authorize the caller | Credentials error; not retried |
| 403 | `forbidden` | The caller cannot use the requested role | Credentials error; not retried |
| 404 | `model_not_found` | The service does not serve `model` | Configuration error; not retried |
| 405 | `method_not_allowed` | The method is not `POST`; also send `Allow: POST` | Configuration error; not retried |
| 413 | `input_too_long` | The body exceeds the service's or gateway's limit, the input count exceeds a gateway limit, or an input exceeds the model's input limit and the service does not truncate it | Multi-input requests split in halves; a single input is rejected without retry |
| 415 | `unsupported_content` | The service cannot embed a media input | Unsupported content; not retried |
| 424 | `model_unavailable` | The service's own model cannot load | Configuration error; not retried |
| 429 | `rate_limited` | The provider or gateway is rate limiting the caller; send `Retry-After` in whole seconds when the provider gave a delay; a gateway's own limit carries no `Retry-After` | Retryable |
| 429 | `insufficient_quota` | The provider's balance, usage cap, or spend limit is exhausted; send `Retry-After` in whole seconds when the provider gave a delay | Retryable, counts toward `MaxAttempts` even with `RetryRateLimits` enabled |
| 500 | `internal_error` | The service produced an invalid result | Retryable |
| 502 | `upstream_credentials` | The provider rejected the service's credentials | Credentials error; not retried |
| 503 | `unavailable` | Any other provider or service failure, including a provider timeout and a provider rejection the service cannot classify | Retryable |

An unclassified 400 or 422 with a recognized wording of an upper input-count, batch, or request limit splits multi-input requests in halves. A Vertex input-too-long error also splits them. Other 400 and 422 responses and a refusal of one input are returned unchanged.

A Kit client also treats 401 and 403 as rejected credentials, except a 403 with code `model_not_found`, which is a configuration error. Neither is retried. It treats 408 and any other 5xx as retryable. It reads `Retry-After` as seconds or an HTTP date, and when its retry settings retry a status, it waits that long, up to their cap. Use the codes above: Kit reads a 400, 413, or 422 by its code, then by its message. An unclassified refusal is unknown and follows the splitting rules above.

For a Gemini 429, Kit treats a `quotaId` containing `PerDay` in the error's quota violations as exhausted quota. It counts those responses toward `MaxAttempts`, even with `RetryRateLimits` enabled. A response naming only per-minute quotas is a rate limit.

A service may close the connection without a response once the caller has disconnected. While the caller is waiting, a failure gets a status from the table.

A text-only service conforms when it embeds text and returns 415 `unsupported_content` for every media input.

## OpenAI text route

A service may also serve `POST {base}/embeddings` for OpenAI-format callers. In Go, `embedserver.Handler` serves both routes from the same backend: a path ending in `/embed` takes the Kit request, and a path ending in `/embeddings` takes this one.

```json
{"model": "example-model", "dimensions": 768, "encoding_format": "float", "input": ["first text", "second text"], "input_type": "query"}
```

- `input` is a string or an array of strings. Each string becomes one text input.
- `input_type: "query"` gives every input the query role. Any other value, or none, gives the document role.
- `model`, `dimensions`, and `encoding_format` follow the Kit request's rules, and so do the error statuses and codes.
- The route takes text only. Any other `input`, including media, gets 400 `invalid_request`.

`Handler` answers with OpenAI's list shape and no `usage`:

```json
{"object": "list", "model": "example-model", "data": [{"object": "embedding", "index": 0, "embedding": [0.12, -0.03]}]}
```

## Kit's built-in server

kennembed requires a model name on `/v1/embed` and returns 415 for media. Its OpenAI-compatible `/v1/embeddings` route returns `usage` and uses the configured default when the request omits `model`. Both routes use the selected [GGUF model's dimensions and context window](kennembed.md#any-gguf-text-models). For the built-in nomic model, vectors default to 768 dimensions and can be shortened to any positive width up to 768. Both routes truncate nomic input at 2,048 tokens including special tokens.

When a text model loads on the CPU, kennembed lowers the whole process to background priority. Only responses for CPU text models carry `Kit-Batch-Items: 1` on the two text routes. Kit clients use their configured batch size for the first request, then send one input per request after receiving this hint. Callers that build their own requests should follow the hint too. GPU text models (Metal, Vulkan, or CUDA) and face requests keep their own batch sizes even when they share a process with a CPU text model.

## Run the check

`embedcheck` sends requests to a running service and checks the parts of this contract listed below. It needs Go and network access to the service:

```sh
go run go.kenn.io/kit/cmd/embedcheck@latest -url https://embed.example.com/v1 -model example-model -dims 768
```

| Flag | Meaning |
|---|---|
| `-url` | Required. The base URL ending in `/v1`. The check posts to `{url}/embed`. Local and private addresses are allowed. |
| `-model` | Required. A model the service serves. |
| `-dims` | Required. The vector size to request, greater than zero. |
| `-api-key-env NAME` | Read the bearer token from environment variable `NAME`. |
| `-media path` | Require the service to embed this file. Repeat for each file. The file extension sets the media type, for example `.png` or `.pdf`. |

The check requires:

- A text query and a text document embed together in one request. Each vector matches the vector from sending that input alone within the response tolerance.
- The same two-input batch, sent once as `float` and once as `base64`, returns a JSON array for every item in `float` and a string for every item in `base64`, with values matching within the response tolerance.
- Every successful response has status 200 and exactly one item per input. Each item has a unique index within the input range.
- Every vector has the requested size, finite values, and at least one nonzero value.
- Each `-media` file embeds. With no `-media` files, a small PNG either embeds or returns 415 `unsupported_content`.
- An unknown model returns 404 `model_not_found`.
- A malformed body, empty `inputs`, and an unknown role each return 400 `invalid_request`. So does an input with both text and media, an input with neither payload, a media type without data, and media with invalid base64.
- `GET` returns 405 `method_not_allowed` with `Allow: POST`.

It prints one line to standard error for each failure it detects. It exits 0 when every rule passes, 1 when any rule fails, and 2 when a flag is missing or invalid, the key variable is unset, or a media file cannot be read or has an unknown extension.

The check covers the request and response shape, indexes, sizes, encodings, batching, declared media support, and the request errors above. It does not test vector quality, hidden changes to input text, input or body size limits, rate limits, or provider failures. The `/embeddings` route is optional, and the check does not call it.

## Build a service

A Go service can wrap any `embedclient.Backend` in `embedserver.Handler`, from `github.com/kenn-io/kennembed/embedserver` in the [Kennembed repository](https://github.com/kenn-io/kennembed), and mount it under `{base}/` to serve both routes. This example puts a service at `https://embed.example.com/v1` in front of a hosted embedding provider, such as one running on AWS:

1. Serve `POST /v1/embed`. Validate the request and return 400 or 404 as in the error table before calling the provider.
2. Send each input's one payload to the provider, text or media, with no added text. Pass the role if the provider takes a task type.
3. Return 415 `unsupported_content` for any media type the provider cannot embed.
4. Translate provider failures with the error table. A provider rate limit becomes 429 with `Retry-After`. A refused provider key becomes 502 `upstream_credentials`. A provider rejection you recognize as a request or configuration error becomes 400 `invalid_request`. Anything else becomes 503 `unavailable`.
5. Return one vector per input with its `index`, in the requested size and encoding.
6. Run `embedcheck` against the service. Add `-media` with a sample of each file type it supports.

Then point a Kit embedder at it:

```toml
api = "kit"
base_url = "https://embed.example.com/v1"
model = "example-model"
dims = 768
api_key = { env = "EMBED_API_KEY" }
```

### Share a provider key through a gateway

Mount `embedserver.Proxy` on an application-owned listener with TLS. Supply a
backend matching the pinned descriptor and an `Authorize` hook that verifies
the application token. Every `Authorize` error produces 401 `unauthorized`
with a fixed message and no `WWW-Authenticate` header. An `Authorize` hook
that reads the body must cap it and restore `r.Body` for the gateway. A negative
`MaxInputs` or `MaxBytes` in a returned `Principal` produces 500 `internal_error`.
If authorization can fail transiently, such as when a token store is down, the application must answer that failure before invoking the gateway.
Build the backend and descriptor from the same
configuration; kit does not check that they match. The provider key stays
on the gateway; clients send the application token as `api_key` in the TOML
above. The application owns any per-principal request limiter and returns the
same limiter on each request. `MaxInputs` and `MaxBytes` limit one request;
zero values and a nil limiter leave that limit unset. Query inputs are allowed;
set `AllowDocuments` to allow document inputs too. Both HTTP routes enforce
the model, dimension, role, and principal limits before calling the backend.
`embedclient.Check` probes a document role, so run it against a gateway with `AllowDocuments` enabled or expect 403 from a query-only gateway.
A query-only gateway answers `/embeddings` with 403 `forbidden` unless the request sets `input_type` to `query`.
The request limiter charges admitted `/embed`, `/embeddings`, and `/lookup` requests. Refused
requests can still consume body-reading and parsing work without being charged;
an application that needs an earlier throttle can add one in `Authorize` or
on its listener.

## Hash lookup

A gateway configured with `ProxyOptions.Cache` also serves `POST {base}/lookup`. The application supplies `VectorCache` storage and a nonblank `Principal.CacheScope` for each authorized principal. A blank scope is a 500 `internal_error`. Scope isolates cache entries; use the same scope only for principals allowed to share vectors.

```json
{
  "model": "example-model",
  "dimensions": 768,
  "vector_space": "optional-vector-identity",
  "encoding_format": "float",
  "inputs": [{"role": "document", "sha256": "<64 lowercase hex characters>"}]
}
```

The hash is SHA-256 of the exact UTF-8 text sent to `/embed`, including prefixes and suffixes. This hashes what the gateway sees and encodes, rather than combining `InputIdentity` with a raw chunk hash. The key also includes the scope, the gateway descriptor's vector identity, and the role. If supplied, `vector_space` must match that identity. Omitting `vector_space` skips the revision check, as `/embed` does. Callers needing the check must obtain the gateway descriptor's `VectorIdentity` fingerprint from the gateway operator and pass it as the gateway's published vector identity. The response contains `model`, indexed `data` vectors, and a `missing` array of indexes; together they cover every input exactly once. `encoding_format` accepts `float` or `base64` as on `/embed`.

Embedding requests populate the cache after vector validation; lookup never calls the provider. Lookup uses the same authorization, body, role, count and request-rate limits as embedding. Applications serving `/lookup` should set `MaxInputs` to limit the number of vectors returned per request. A cache read failure returns 503 `unavailable`; malformed cache results return 500. A cached vector with the wrong dimension, non-finite values, or all zero values fails the entire lookup with 500 `internal_error`, causing `LookupEncodeFunc` to fail the fill. A gateway without a cache returns 404 for lookup. `LookupEncodeFunc` requires a gateway with a cache; it hashes its supplied strings without adding affixes, and sends only misses to `/embed`. It fails on lookup errors rather than sending all text as a fallback. Concurrent cold requests can both embed the same text.
