# embedclient invariants

- Accept a caller-owned `*http.Client` without modifying it. A nil client
  uses Transport.Timeout from embedconfig.
- Let only the caller's context limit `ReadImage`; CPU reads can take several minutes.
  Retry only a `TransportError` or a retryable `APIError` while the context is active.
- With zero `Options.Retry`, retry only local Kennembed backpressure (loopback,
  `Server: kennembed`, rate-limit 429 and a positive `Retry-After`). Stop when
  the context ends. An explicit retry policy takes precedence. Retry only a `Retryable` `APIError` and a
  `TransportError`, never an input or credential rejection, and stop when the
  context ends. `Retry-After` stays on `APIError` either way.
  `Retry.RetryRateLimits` retries a rate-limit 429 without limit; a
  spent-quota 429 spends `MaxAttempts`.
  `OllamaMetalRecovery` is separate: keep usable vectors and recover the
  others through Ollama's native embed route.
- A transport timeout on a multi-input text or lookup request splits it into halves
  before retrying. Continue splitting until requests succeed or reach one
  input. Do not split after the caller's context ends. Split a response over
  `MaxResponseBytes` the same way, and keep later requests at the smaller size.
- Split a multi-input request refused with a 413, an unclassified 400/422 with a recognized wording of an upper input-count, batch, or request limit, or a Vertex input-too-long error. Return other 400/422 responses and single-input refusals unchanged.
- On HTTP 413, halve the face box count and continue from the first unprocessed box. Preserve caller indexes and return a single-box refusal unchanged.
- Do not return a short vector slice. A failed request fails the call.
- Reorder by the per-request `index`. Do not treat that index as an offset
  into a larger `vector.EncodeBatched` input.
- `Embed` applies role prefixes to raw content. `EncodeFunc` sends the
  strings it is given, because fitted text already includes them.
- Every non-2xx response is an `APIError` with a `Reason`. Kit reads at
  most 4 KiB of the body to classify it. A 429 reporting a spent balance or
  limit, or a Google `quotaId` containing `PerDay`, has
  `ReasonQuotaExhausted`. It keeps normalized guidance from
  complete Kit responses of at most 4 KiB only for matching statuses and codes
  `input_too_long`, `unsupported_content`, and `model_not_found`. Only
  `ReasonInputTooLong`, `ReasonContentPolicy`, and `ReasonInputFailed` are `InputRejected`; a 400
  Kit cannot attribute to the input is `ReasonUnknown` or
  `ReasonInvalidRequest`, so a misconfigured endpoint never looks like a bad
  document. A 401 or 403 is `CredentialsRejected` unless the reason is
  `ReasonInvalidRequest`; neither case is a reason to skip one document. Retry 408, 429, and 5xx unless they reject the input.
  `CredentialsRejected` and `Retryable` read the status and the reason, so
  they also classify upstream credential failures reported through Kit.
- A transport failure is a `*TransportError`, including a failure while
  reading a response body. Its message stays generic because the cause can
  name internal hosts; `Unwrap` keeps the cause, so a deadline or cancel
  still matches `errors.Is`. Timeouts report `embed request timed out` and
  other failures report `embed request failed`.
- An invalid vector is a `*VectorError` whose `Index` is the caller's input
  position, not the position inside one request. Recovery reads the index
  with `errors.AsType`, never by parsing the message.
- A request waiting for Ollama recovery on another request returns when its
  own context ends.
- Ollama recovery embeds (unload, retry, CPU pass) use a 30 minute timeout
  instead of the per-request client timeout. A CPU re-encode or model reload
  can take many minutes; the caller's context still bounds them.
- Normalize with L2 only when the model normalization says so. Always reject
  a non-finite component, a null component, or a zero norm.
- Do not copy provider bodies into errors.
- Vertex `gemini-embedding-2` models use `:batchEmbedContents` with up to
  250 inputs and send `autoTruncate: false` in every request's
  `embedContentConfig`. That endpoint has no `truncated` flag, so without it
  Vertex silently returns a vector of the first 8,192 tokens. With it, an
  over-limit input fails the batch with a 400 that classifies as
  `ReasonInputTooLong`, and the batch is split until that input is alone.
- A Vertex `gemini-embedding-2` client needs a role prefix or formatter.
  The model ignores task types, so without one a query and a document with
  the same text get the same vector. Kit must not add prefixes itself: they
  are part of the vector identity and the embedfit token budget.
- Pack same-role inputs, or mixed roles for Vertex, with the effective item cap. When both token fields
  are positive, the cap is min(Items, MaxTokens/InputTokenUpperBound), and
  at least 1 when Items and that quotient are at least 1. New returns an
  error when InputTokenUpperBound is greater than MaxTokens.
- New accepts only the cosine metric. EncodeFunc serves the cosine pipeline
  and must not silently accept dot_product or l2.
- Encoding format must be empty, float, or base64. An embedding is a JSON
  array of finite numbers or a base64 string of little-endian float32 values.
- LookupEncodeFunc hashes its supplied text exactly, including affixes; it adds none, requires a gateway cache, and never falls back after lookup failure.
