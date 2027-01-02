// Package embedclient calls Kit, OpenAI-compatible, and Vertex embedding endpoints.
//
// ReadImage sends a PNG or JPEG to Kennembed for text recognition.
// Use ReadImageWith to select PP-OCRv6 tiny, supply an API key, or use plain HTTP
// on a trusted private network. Only the caller's context limits either read.
// While that context is active, retry only a TransportError or an APIError
// whose Retryable method returns true.
//
// Vertex predict requests use task type RETRIEVAL_DOCUMENT for document roles
// and RETRIEVAL_QUERY for query roles. Gemini embedding 2 uses
// batchEmbedContents and ignores task types, so New requires a role prefix or
// formatter that carries its task, such as "task: search result | query: " for
// queries and "title: none | text: " for documents. Both request
// Model.Dimensions with automatic truncation off and always return float
// vectors. InputTypeMode, RequestDimensions, and EncodingFormat do not change
// a Vertex request.
//
// Vertex sends up to 250 inputs per request for gemini-embedding-2,
// gemini-embedding-001, text-embedding-005, and
// text-multilingual-embedding-002, and one for other models, further capped
// by Batch.Items. A Vertex 400 that names a token limit is an input rejection;
// a request with more than one input is split in halves when it receives one.
// For gemini-embedding-2 that 400 means one input is over 8,192 tokens, since
// a full batch of inputs under that limit is accepted. For the predict models,
// set Batch.Items so a request stays under 20,000 tokens to avoid failed first
// attempts.
// GoogleHTTPClient supplies Application Default Credentials; pass it as
// Options.HTTP.
//
// The caller owns the HTTP client when it supplies one. This package clones
// that client, pins requests to the configured origin, and can attach a bearer
// token. A multi-input request that times out is split into halves, recursively,
// while the caller's context remains active. By default the client honors
// Retry-After for local Kennembed rate limits until the context ends.
// Set Options.Retry to override this or to retry other transient failures.
// A multi-input request refused with a 413 is split in halves. An unclassified
// 400/422 with a recognized wording of an upper input-count, batch, or request
// limit also splits it, as does a Vertex input-too-long error. Other 400/422
// responses are returned unchanged. A
// single-input refusal keeps its classification.
// A non-2xx response, a short body, or a vector that fails validation fails
// the whole call.
//
// A successful response's Kit-Batch-Items header lowers the inputs per text
// request to its value, never above Batch.Items, starting with the next
// request. The first request uses Batch.Items, and a later successful response
// may change the hint.
// Response indexes are applied inside each request. A missing index on every item means the
// provider kept request order.
//
// Ollama on Apple Metal can answer HTTP 200 with a vector that is not a real
// number. Set OllamaMetalRecovery to keep the usable vectors and send only
// the bad inputs to Ollama's native embed route. That request unloads the
// current runner, retries it once, and then encodes those inputs once with
// the GPU off. Those recovery requests use a 30 minute timeout instead of
// the per-request timeout, because a CPU pass can take many minutes. The endpoint path must end in /v1. The switch is not part of the
// vector identity.
//
//	client, err := embedclient.New(embedclient.Options{
//	    Model: embedconfig.Model{
//	        Name: "nomic-embed-text", Dimensions: 768,
//	        Metric: embedconfig.MetricCosine,
//	        Normalization: embedconfig.NormalizationNone,
//	    },
//	    Deployment: embedconfig.Deployment{
//	        BaseURL: "http://127.0.0.1:11434/v1",
//	    },
//	    OllamaMetalRecovery: true,
//	})
//
// Leave the switch off for every other endpoint.
//
// New accepts only a cosine metric. A token budget lowers how many inputs
// share one request. Response embeddings are a JSON array of finite numbers
// or a base64 string of little-endian float32 values. The encoding format is
// empty, float, or base64.
//
// Failures are typed. APIError reports the status, a Reason derived from the
// status and the provider's error code or message, and whether a retry may
// help. The provider body itself is never kept. For Kit services, Message
// holds guidance for input_too_long, unsupported_content, and model_not_found.
// TransportError keeps the network cause behind a generic message: "embed
// request timed out" for a timeout and "embed request failed" for other
// transport failures.
// VectorError names the input whose vector failed validation, and matches
// ErrInvalidVector. If a vector is invalid or the server reports a non-finite
// JSON value in a 500, EmbedTexts tries a fixed sentence after configured
// retries and optional Ollama recovery. Only EmbedTexts without a named
// formatter can give the sentence the same role, prefix, and suffix as every
// input in the request, so only those calls run this check.
// If the sentence succeeds, the client resends only the failed request with the same retry policy.
// A second invalid result gives an APIError with ReasonInputFailed, so callers can isolate
// the bad input without skipping documents when the model itself fails.
//
// Embed and EmbedTexts apply the role prefix and suffix to raw content.
// EncodeFunc sends its strings unchanged, so text from embedfit.Prepared is
// not wrapped a second time.
//
// A Kit client for Gemini embedding 2 requires a role prefix or formatter when
// Embed or EmbedInputs formats text. Encode accepts preformatted text.
//
// An Input carries a role and one payload: Text, or MediaType with Data.
// EmbedInputs adds role affixes to text inputs. Encode sends inputs as given
// and implements Backend. Neither joins, trims, nor splits text. Kit services
// receive inputs over the HTTP contract at
// https://github.com/kenn-io/kit/blob/main/docs/embedding-http.md, and Check
// tests a service against it. A media input goes in its own request to a Kit
// service or to Vertex gemini-embedding-2. OpenAI-compatible services and
// other Vertex models reject media with embedmodel.ErrUnsupportedContent. The
// same error identifies a Kit service that reports unsupported content. Embed
// remains text-only.
package embedclient
