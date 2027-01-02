package embedclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	jsonv2 "encoding/json/v2"

	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedmodel"
	"go.kenn.io/kit/vector"
)

// Options configures a text embedding client.
type Options struct {
	Model      embedconfig.Model
	Roles      embedconfig.Roles
	Deployment embedconfig.Deployment
	Batch      embedconfig.Batch
	Transport  embedconfig.Transport
	// APIKey is the resolved bearer token. It is not part of any identity.
	// Empty means the request does not add an Authorization header.
	APIKey string
	// HTTP is an optional caller-owned client. New clones it and leaves the
	// original unchanged. Nil uses Transport.Timeout and shares a copy of
	// the default *http.Transport with HTTP/2 health checks enabled.
	// Other default transport types are used as is.
	// The copy omits handlers registered with RegisterProtocol. Callers that
	// rely on one should pass their own client.
	// For Vertex, a client with no timeout also uses Transport.Timeout.
	HTTP *http.Client
	// OllamaMetalRecovery recovers a response that contains an unusable
	// vector when the endpoint is an Ollama /v1 URL. Valid vectors are kept.
	// The bad inputs are sent to Ollama's native embed route, which unloads
	// the current runner, retries that runner once, and then tries once with
	// the GPU disabled. Those recovery requests use a 30 minute timeout in
	// place of Transport.Timeout and the caller's client timeout; the Embed
	// context still bounds them.
	// The switch does not change the vector identity.
	OllamaMetalRecovery bool
	// Retry retries requests that fail in a way that may succeed later. The
	// zero value retries only local Kennembed backpressure.
	Retry Retry
}

// Client sends text embedding requests.
type Client struct {
	api            embedconfig.API
	http           *http.Client
	recoveryHTTP   *http.Client // ollamaRecoveryTimeout instead of Transport.Timeout
	endpoint       string
	model          embedconfig.Model
	roles          embedconfig.Roles
	batchItems     int // same-role cap after applying a token budget
	maxResponse    int64
	serviceURL     string
	ollamaRecovery bool
	retry          Retry
	hint           atomic.Int32 // inputs per request the server asked for; 0 means none
	fit            atomic.Int32 // inputs per request whose response fits maxResponse; 0 means unknown
	ignoreHint     bool         // Check sends real batches whatever the server asks
}

// New validates opts and returns a client pinned to the deployment origin.
// The metric must be cosine, and the encoding format must be empty, float,
// or base64. A token budget lowers the same-role item cap.
func New(opts Options) (*Client, error) {
	model, err := opts.Model.Prepared()
	if err != nil {
		return nil, err
	}
	if err := validateEncodedModel(model); err != nil {
		return nil, err
	}
	roles, err := opts.Roles.Prepared()
	if err != nil {
		return nil, err
	}
	deployment, err := opts.Deployment.Prepared()
	if err != nil {
		return nil, err
	}
	batch, err := opts.Batch.Prepared()
	if err != nil {
		return nil, err
	}
	items, err := batchItemCap(batch)
	if err != nil {
		return nil, err
	}
	transport, err := opts.Transport.Prepared()
	if err != nil {
		return nil, err
	}
	canonical, err := deployment.Canonical()
	if err != nil {
		return nil, err
	}
	if opts.OllamaMetalRecovery {
		if err := validateOllamaService(canonical); err != nil {
			return nil, err
		}
	}
	endpoint := embeddingsURL(canonical)
	if deployment.API == embedconfig.APIKit {
		endpoint = canonical + "/embed"
	}
	if deployment.API == embedconfig.APIVertex {
		method := ":predict"
		limit := 1
		switch {
		case isGeminiEmbedding2(model.Name):
			method = ":batchEmbedContents"
			limit = vertexMaxBatchItems
			if err := validateGeminiEmbedding2Roles(roles); err != nil {
				return nil, err
			}
		case vertexBatchModels[model.Name]:
			limit = vertexMaxBatchItems
		}
		endpoint = canonical + "/" + url.PathEscape(model.Name) + method
		items = min(items, limit)
	}
	parsed, err := url.Parse(canonical)
	if err != nil {
		return nil, fmt.Errorf("embed endpoint is invalid: %w", err)
	}
	origin, err := embedconfig.Origin(parsed)
	if err != nil {
		return nil, err
	}
	pinned := pinClient(opts.HTTP, origin, opts.APIKey, transport.Timeout)
	if deployment.API == embedconfig.APIVertex && pinned.Timeout == 0 {
		pinned.Timeout = transport.Timeout
	}
	// A CPU re-encode or a model reload can take minutes, far past a
	// per-request timeout, so recovery has its own, much longer bound.
	recovery := *pinned
	recovery.Timeout = ollamaRecoveryTimeout
	return &Client{
		api:            deployment.API,
		http:           pinned,
		recoveryHTTP:   &recovery,
		endpoint:       endpoint,
		serviceURL:     canonical,
		ollamaRecovery: opts.OllamaMetalRecovery,
		retry:          opts.Retry,
		model:          model,
		roles:          roles,
		batchItems:     items,
		maxResponse:    int64(transport.MaxResponseBytes),
	}, nil
}

// Embed encodes inputs in request order. An empty list returns nil.
// OpenAI-compatible inputs that do not share a role are sent in separate
// requests because input_type is one field per request.
func (c *Client) Embed(ctx context.Context, inputs []embedmodel.Content) ([][]float32, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	return c.embed(ctx, inputs, true)
}

func (c *Client) embed(ctx context.Context, inputs []embedmodel.Content, format bool) ([][]float32, error) {
	prepared, err := c.prepare(inputs, format)
	if err != nil {
		return nil, err
	}
	return c.embedPrepared(ctx, prepared)
}

func (c *Client) embedPrepared(ctx context.Context, prepared []encoded) ([][]float32, error) {
	out := make([][]float32, len(prepared))
	for start := 0; start < len(prepared); {
		end := start + 1
		for end < len(prepared) && (c.api == embedconfig.APIVertex || c.api == embedconfig.APIKit || prepared[end].role == prepared[start].role) && prepared[start].input.MediaType == "" && prepared[end].input.MediaType == "" && end-start < c.requestItems() {
			end++
		}
		vectors, err := c.postBatch(ctx, prepared[start:end])
		if err != nil {
			return nil, batchInputError(err, prepared[start:end])
		}
		for i, vec := range vectors {
			out[prepared[start+i].index] = vec
		}
		start = end
	}
	return out, nil
}

// recoveryError marks a failure of Ollama recovery, which retries the bad
// inputs on its own. Splitting the original batch cannot make it succeed.
type recoveryError struct{ err error }

func (e *recoveryError) Error() string { return e.err.Error() }

func (e *recoveryError) Unwrap() error { return e.err }

// splittableTimeout reports whether err is a timeout of the primary embeddings
// request, which a smaller batch can avoid.
func splittableTimeout(err error) bool {
	if _, ok := errors.AsType[*recoveryError](err); ok {
		return false
	}
	transport, ok := errors.AsType[*TransportError](err)
	return ok && transport.Timeout()
}

// errBatchLowered ends the retries of a request that holds more inputs than
// the server's latest batch hint allows, so postBatch splits it instead.
var errBatchLowered = errors.New("server lowered its batch size")

func (c *Client) postBatch(ctx context.Context, inputs []encoded) ([][]float32, error) {
	// limit is the hint that rejected the batch. Splitting at it, not at a
	// fresh read that a concurrent response may have raised, keeps both
	// halves nonempty.
	var limit int
	send := func() ([][]float32, error) {
		// A failed attempt, or another call during the backoff, can teach a
		// smaller hint, so every attempt checks it.
		if limit = c.requestItems(); len(inputs) > limit {
			return nil, errBatchLowered
		}
		return c.post(ctx, inputs)
	}
	vectors, err := retryCall(ctx, c.retry, len(inputs) > 1, send)
	if ctx.Err() == nil && errors.Is(err, ErrInvalidVector) && inputs[0].check != nil {
		if probeErr := c.checkModel(ctx, inputs[0].check, err); probeErr != nil {
			return nil, probeErr
		}
		vectors, err = retryCall(ctx, c.retry, len(inputs) > 1, send)
		if ctx.Err() == nil && errors.Is(err, ErrInvalidVector) {
			if api, ok := errors.AsType[*APIError](err); ok {
				api.Reason = ReasonInputFailed
				return nil, err
			}
			return nil, errors.Join(&APIError{StatusCode: http.StatusOK, Reason: ReasonInputFailed}, err)
		}
	}
	if errors.Is(err, errBatchLowered) {
		return c.splitBatch(ctx, inputs, limit)
	}
	_, isRecoveryError := errors.AsType[*recoveryError](err)
	_, requestLimited := errors.AsType[*requestLimitError](err)
	apiErr, isAPIError := errors.AsType[*APIError](err)
	splitRefusal := !isRecoveryError && isAPIError && (requestLimited || apiErr.StatusCode == http.StatusRequestEntityTooLarge || c.api == embedconfig.APIVertex && apiErr.Reason == ReasonInputTooLong)
	oversized := !isRecoveryError && errors.Is(err, ErrResponseTooLarge)
	if oversized {
		c.lowerFit(len(inputs) / 2)
	}
	if (!splittableTimeout(err) && !splitRefusal && !oversized) || len(inputs) < 2 || ctx.Err() != nil {
		return vectors, publicError(err)
	}
	return c.splitBatch(ctx, inputs, len(inputs)/2)
}

// A rejected probe says nothing about the caller's input. Keep the original
// failure so callers do not skip a document when the model itself is broken.
func (c *Client) checkModel(ctx context.Context, check []encoded, cause error) error {
	_, err := retryCall(ctx, c.retry, false, func() ([][]float32, error) {
		return c.post(ctx, check)
	})
	api, ok := errors.AsType[*APIError](err)
	if errors.Is(err, ErrInvalidVector) || (ok && api.InputRejected()) {
		return errors.Join(cause, ctx.Err())
	}
	return publicError(err)
}

// splitBatch posts inputs[:middle] and then inputs[middle:], each through
// postBatch so it applies the limit as it stands then.
func (c *Client) splitBatch(ctx context.Context, inputs []encoded, middle int) ([][]float32, error) {
	left, err := c.postBatch(ctx, inputs[:middle])
	if err != nil {
		return nil, err
	}
	right, err := c.postBatch(ctx, inputs[middle:])
	if err != nil {
		return nil, remapVectorIndex(err, func(i int) int { return middle + i })
	}
	return append(left, right...), nil
}

// EmbedTexts encodes plain texts for one role, like Embed with a text Content
// per string. The role prefix and suffix are applied.
func (c *Client) EmbedTexts(ctx context.Context, role embedconfig.Role, texts []string) ([][]float32, error) {
	inputs := make([]embedmodel.Content, len(texts))
	for i, text := range texts {
		inputs[i] = embedmodel.Content{Role: role, Text: text}
	}
	prepared, err := c.prepare(inputs, true)
	if err != nil || len(prepared) == 0 {
		return nil, err
	}
	// The caller applies a named formatter, so Kit cannot format the sentence.
	if c.roles.DocumentFormatter == "" && c.roles.QueryFormatter == "" {
		text, _ := embedmodel.Format(role, "The quick brown fox jumps over the lazy dog.", c.roles)
		check := []encoded{{role: role, text: text}}
		for i := range prepared {
			prepared[i].check = check
		}
	}
	return c.embedPrepared(ctx, prepared)
}

// EncodeFunc adapts one role to vector.EncodeFunc.
// The texts are sent as given. A fitter's prepared text already includes
// its role prefix and suffix, so this path does not add them again.
// New rejects every metric other than cosine, so this cannot feed the
// cosine pipeline from a different distance.
func (c *Client) EncodeFunc(role embedconfig.Role) vector.EncodeFunc {
	return func(ctx context.Context, texts []string) ([][]float32, error) {
		inputs, err := textInputs(role, texts)
		if err != nil || len(inputs) == 0 {
			return nil, err
		}
		return c.embed(ctx, inputs, false)
	}
}

func textInputs(role embedconfig.Role, texts []string) ([]embedmodel.Content, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if role != embedconfig.RoleDocument && role != embedconfig.RoleQuery {
		return nil, errors.New("embed role must be document or query")
	}
	inputs := make([]embedmodel.Content, len(texts))
	for i, text := range texts {
		if embedmodel.BlankText(text) {
			return nil, fmt.Errorf("embed input %d: %w", i, vector.ErrEmptyEmbeddingInput)
		}
		inputs[i] = embedmodel.Content{Role: role, Kind: embedmodel.KindText, Text: validText(text)}
	}
	return inputs, nil
}

// validText replaces each invalid UTF-8 byte with U+FFFD, because a JSON request
// cannot carry it. The service contract and vector.Split do the same, so one
// stray byte does not fail a batch.
func validText(text string) string {
	if utf8.ValidString(text) {
		return text
	}
	return string([]rune(text))
}

type encoded struct {
	index int
	role  embedconfig.Role
	text  string
	input Input
	// check is an ordinary sentence with the same role and formatting. Without
	// it, an invalid vector is never blamed on the input.
	check []encoded
}

func (c *Client) prepare(inputs []embedmodel.Content, format bool) ([]encoded, error) {
	out := make([]encoded, len(inputs))
	for i, input := range inputs {
		text, err := input.EmbedText()
		if err != nil {
			return nil, fmt.Errorf("embed input %d: %w", i, err)
		}
		if embedmodel.BlankText(text) {
			return nil, fmt.Errorf("embed input %d: %w", i, vector.ErrEmptyEmbeddingInput)
		}
		if format {
			text, err = c.formatText(input.Role, text)
			if err != nil {
				return nil, fmt.Errorf("embed input %d: %w", i, err)
			}
			if embedmodel.BlankText(text) {
				return nil, fmt.Errorf("embed input %d: %w", i, vector.ErrEmptyEmbeddingInput)
			}
		}
		out[i] = encoded{index: i, role: input.Role, text: validText(text)}
	}
	return out, nil
}

func (c *Client) post(ctx context.Context, inputs []encoded) ([][]float32, error) {
	texts := make([]string, len(inputs))
	for i, input := range inputs {
		texts[i] = input.text
	}
	var body []byte
	var err error
	switch c.api {
	case embedconfig.APIVertex:
		body, err = c.vertexRequestBody(inputs)
	case embedconfig.APIKit:
		in := make([]Input, len(inputs))
		for i, input := range inputs {
			in[i] = input.input
			in[i].Role = input.role
			if in[i].MediaType == "" {
				in[i].Text = input.text
			}
		}
		body, err = jsonv2.Marshal(struct {
			Model      string  `json:"model"`
			Dimensions int     `json:"dimensions"`
			Encoding   string  `json:"encoding_format,omitempty"`
			Inputs     []Input `json:"inputs"`
		}{c.model.Name, c.model.Dimensions, c.model.EncodingFormat, in})
	default:
		body, err = c.requestBody(inputs[0].role, texts)
	}
	if err != nil {
		return nil, err
	}
	payload, err := c.postJSON(ctx, c.endpoint, body)
	var vectors [][]float32
	var problems []error
	switch {
	case c.ollamaRecovery && errors.Is(err, ErrInvalidVector):
		// A serialization failure gives no index, so recover the whole request.
		vectors = make([][]float32, len(texts))
		problems = make([]error, len(texts))
		for i := range texts {
			problems[i] = &VectorError{Index: i, Err: err}
		}
		err = nil
	case err != nil:
		return nil, err
	case c.api == embedconfig.APIVertex:
		vectors, problems, err = c.classifyVertex(payload, len(texts))
	default:
		vectors, problems, err = c.classify(payload, len(texts))
	}
	if err != nil {
		return nil, err
	}
	if len(problems) == 0 {
		return vectors, nil
	}
	if !c.ollamaRecovery {
		return nil, problems[0]
	}
	vectors, err = c.recoverOllama(ctx, texts, vectors, problems)
	if err != nil {
		err = &recoveryError{err: err}
	}
	return vectors, err
}

func embeddingsURL(canonical string) string {
	if strings.HasSuffix(canonical, "/embeddings") {
		return canonical
	}
	return canonical + "/embeddings"
}

// requestBody is split so the wire struct stays next to the encoder.
func (c *Client) requestBody(role embedconfig.Role, texts []string) ([]byte, error) {
	payload := wireRequest{Model: c.model.Name, Input: texts}
	if c.roles.InputType == embedconfig.InputTypeRetrieval {
		payload.InputType = string(role)
	}
	if c.model.RequestDimensions {
		payload.Dimensions = c.model.Dimensions
	}
	if c.model.EncodingFormat != "" {
		payload.EncodingFormat = c.model.EncodingFormat
	}
	body, err := jsonv2.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("embed request encoding failed: %w", err)
	}
	return body, nil
}

func validateEncodedModel(model embedconfig.Model) error {
	if model.Metric != embedconfig.MetricCosine {
		return errors.New("embed model metric must be cosine")
	}
	switch model.EncodingFormat {
	case "", "float", "base64":
		return nil
	default:
		return errors.New("embed encoding format must be empty, float, or base64")
	}
}

// batchItemCap is how many same-role inputs fit in one request.
// With a token budget the cap is min(Items, MaxTokens/InputTokenUpperBound).
// An input that cannot fit in MaxTokens is an error, not a one-item request.
func batchItemCap(batch embedconfig.Batch) (int, error) {
	if batch.MaxTokens == 0 && batch.InputTokenUpperBound == 0 {
		return batch.Items, nil
	}
	if batch.MaxTokens <= 0 || batch.InputTokenUpperBound <= 0 || batch.InputTokenUpperBound > batch.MaxTokens {
		return 0, errors.New("embed batch per-input token bound must fit in the aggregate cap")
	}
	byTokens := batch.MaxTokens / batch.InputTokenUpperBound
	if byTokens < 1 {
		return 0, errors.New("embed batch per-input token bound must fit in the aggregate cap")
	}
	items := min(batch.Items, byTokens)
	if items < 1 {
		return 0, errors.New("embed batch items must be positive")
	}
	return items, nil
}

func batchInputError(err error, inputs []encoded) error {
	err = remapVectorIndex(err, func(i int) int { return inputs[i].index })
	if len(inputs) == 1 && inputs[0].input.MediaType != "" {
		return fmt.Errorf("embed input %d: %w", inputs[0].index, err)
	}
	return err
}
