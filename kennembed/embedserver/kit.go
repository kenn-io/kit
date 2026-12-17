package embedserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedmodel"
	"go.kenn.io/kit/internal/embedassets"
)

const maxRequestBody = 64 << 20

// Local runs text embedding models without starting an HTTP service.
type Local struct{ h *handler }

// NewLocal opens the model engine. The caller must close it after calls finish.
func NewLocal(ctx context.Context, dir, library string) (*Local, error) {
	return NewLocalModel(ctx, dir, library, "")
}

// NewLocalModel opens the model engine with the given default text model.
// The caller must close it after calls finish. An empty model uses the default.
func NewLocalModel(ctx context.Context, dir, library, model string) (*Local, error) {
	e, err := openModelsContext(ctx, dir, library, model, io.Discard)
	if err != nil {
		return nil, err
	}
	return newLocal(e), nil
}

func newLocal(e engine) *Local {
	gate := make(chan struct{}, 1)
	if m, ok := e.(*models); ok {
		// Face inference and CPU text share one slot; see models.cpuSlot.
		gate = m.cpuSlot
	}
	h := &handler{engine: e, gate: gate, previews: make(chan struct{}, 1), log: io.Discard}
	// Multi-model *models owns a per-model batcher inside each textSlot.
	if _, multi := e.(multiModelEngine); !multi {
		if b, ok := e.(batchEngine); ok {
			// Batches hold inputs from several requests, so no one request's
			// cancellation may stop them; close waits for them instead.
			h.batches = newBatcher(context.Background(), b)
		}
	}
	return &Local{h: h}
}

// Close releases the model engine after active calls finish.
func (l *Local) Close() error {
	l.h.gate <- struct{}{}
	defer func() { <-l.h.gate }()
	if l.h.batches != nil {
		l.h.batches.close()
	}
	return l.h.engine.Close()
}

// IsCPU reports whether the active text engine is running on the CPU.
func (l *Local) IsCPU() bool {
	if c, ok := l.h.engine.(interface{ isCPU() bool }); ok {
		return c.isCPU()
	}
	return false
}

// Encode encodes text as given using the server's default text model.
func (l *Local) Encode(ctx context.Context, dims int, inputs []embedclient.Input) ([][]float32, error) {
	return l.encodeModel(ctx, "", dims, inputs)
}

func (l *Local) encodeModel(ctx context.Context, modelName string, dims int, inputs []embedclient.Input) ([][]float32, error) {
	if dims < 0 {
		return nil, embedclient.ErrInvalidDimensions
	}
	if err := validateLocalInputs(inputs); err != nil {
		return nil, err
	}
	texts := make([]string, len(inputs))
	for i, input := range inputs {
		texts[i] = input.Text
	}
	out, _, _, err := l.h.embedAllFor(ctx, modelName, dims, texts)
	if err != nil {
		if _, ok := errors.AsType[*invalidDimensionsError](err); ok {
			return nil, embedclient.ErrInvalidDimensions
		}
		return nil, err
	}
	return out, nil
}

func validateLocalInputs(inputs []embedclient.Input) error {
	for _, input := range inputs {
		if err := input.Validate(); err != nil {
			return err
		}
		if input.MediaType != "" {
			return embedmodel.ErrUnsupportedContent
		}
	}
	return nil
}

// Match the model cards for Nomic Embed Text v1.5 and Qwen3 Embedding.
// Unrecognized GGUFs keep generic prefix truncation without a quality guarantee.
type shorteningRecipe struct {
	minDims int
	center  bool
}

func modelShortening(name string, width int) shorteningRecipe {
	switch strings.ToLower(name) {
	case "nomic-embed-text-v1.5":
		if width == 768 {
			return shorteningRecipe{center: true}
		}
	case "qwen3 embedding 0.6b", "qwen3 embedding 4b", "qwen3 embedding 8b":
		if width >= 32 {
			return shorteningRecipe{minDims: 32}
		}
	}
	return shorteningRecipe{}
}

var errInvalidEmbedding = errors.New("invalid embedding")

func normalizeVectors(vectors [][]float32, dims int, center bool) error {
	for i, v := range vectors {
		if dims < 1 || dims > len(v) {
			return &invalidDimensionsError{max: len(v)}
		}
		var mean float64
		if center {
			// Nomic applies LayerNorm before slicing. Its positive scale
			// cancels in the final L2 normalization, leaving just the mean.
			for _, x := range v {
				mean += float64(x)
			}
			mean /= float64(len(v))
		}
		v = v[:dims]
		var squared float64
		for _, x := range v {
			y := float64(x) - mean
			squared += y * y
		}
		if squared == 0 || math.IsNaN(squared) || math.IsInf(squared, 0) {
			return fmt.Errorf("%w for input %d", errInvalidEmbedding, i)
		}
		norm := math.Sqrt(squared)
		for j, x := range v {
			v[j] = float32((float64(x) - mean) / norm)
		}
		vectors[i] = v
	}
	return nil
}

func encodeEmbedding(v []float32, format string) any {
	if format != "base64" {
		return v
	}
	data := make([]byte, len(v)*4)
	for i, x := range v {
		binary.LittleEndian.PutUint32(data[i*4:], math.Float32bits(x))
	}
	return base64.StdEncoding.EncodeToString(data)
}

// Handler serves the Kit embedding HTTP contract for the named models.
func Handler(backend embedclient.Backend, models []string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !checkKitRoute(w, r, false) {
			return
		}
		serveKit(w, r, backend, maxRequestBody, func(model string, dims int, inputs []embedclient.Input) (int, *admissionFailure) {
			if !slices.Contains(models, model) {
				return 0, &admissionFailure{404, "model_not_found", "model not found"}
			}
			if failure := validateInputs(inputs); failure != nil {
				return 0, failure
			}
			return dims, nil
		}, nil)
	})
}

// localModelHandler serves /v1/embed for a Local server, accepting any valid
// text model (built-in aliases, ollama:<name>, local GGUF paths, or HF refs).
func localModelHandler(local *Local) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !checkKitRoute(w, r, false) {
			return
		}
		var selectedModel string
		adapter := localModelBackend{local: local, model: &selectedModel}
		serveKit(w, r, adapter, maxRequestBody, func(model string, dims int, inputs []embedclient.Input) (int, *admissionFailure) {
			name, _, _ := strings.Cut(model, "@")
			if p, ok := local.h.pairs[name]; ok {
				selectedModel = model
				return p.admit(model, dims, inputs)
			}
			if _, local, err := embedassets.LocalModelPath(model); local && err != nil {
				return 0, &admissionFailure{400, "invalid_request", err.Error()}
			}
			if !embedassets.ValidTextModelName(model) {
				return 0, &admissionFailure{404, "model_not_found", "model not found"}
			}
			if failure := validateInputs(inputs); failure != nil {
				return 0, failure
			}
			selectedModel = model
			return dims, nil
		}, nil)
	})
}

type localModelBackend struct {
	local *Local
	model *string
}

func (b localModelBackend) Encode(ctx context.Context, dims int, inputs []embedclient.Input) ([][]float32, error) {
	name, _, _ := strings.Cut(*b.model, "@")
	if p, ok := b.local.h.pairs[name]; ok {
		return b.local.h.encodePair(ctx, p, inputs)
	}
	return b.local.encodeModel(ctx, *b.model, dims, inputs)
}

// localBackend returns the local server behind backend and the text model the
// request used, or nil for a remote provider, so responses can carry the
// batch hint for that model.
func localBackend(backend any) (*Local, string) {
	switch b := backend.(type) {
	case *Local:
		return b, "" // Local.Encode uses the configured default.
	case localModelBackend:
		return b.local, *b.model
	}
	return nil, ""
}

type admissionFailure struct {
	status        int
	code, message string
}

func validateInputs(inputs []embedclient.Input) *admissionFailure {
	for _, input := range inputs {
		if input.Validate() != nil {
			return &admissionFailure{400, "invalid_request", "invalid input"}
		}
	}
	return nil
}

type kitError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	var body kitError
	body.Error.Code, body.Error.Message = code, message
	_ = json.MarshalWrite(w, body)
}

func checkKitRoute(w http.ResponseWriter, r *http.Request, lookup bool) bool {
	openai := strings.HasSuffix(r.URL.Path, "/embeddings")
	if !openai && !strings.HasSuffix(r.URL.Path, "/embed") && (!lookup || !strings.HasSuffix(r.URL.Path, "/lookup")) {
		http.NotFound(w, r)
		return false
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeError(w, 405, "method_not_allowed", "POST required")
		return false
	}
	return true
}

type kitRequest struct {
	Model      string              `json:"model"`
	Dimensions int                 `json:"dimensions"`
	Encoding   string              `json:"encoding_format"`
	Inputs     []embedclient.Input `json:"inputs"`
	Input      jsonv1.RawMessage   `json:"input"`
	InputType  string              `json:"input_type"`
}

type kitResponse struct {
	Model  string `json:"model"`
	Data   []item `json:"data"`
	Object string `json:"object,omitempty"`
}

func serveKitProxy(w http.ResponseWriter, r *http.Request, backend embedclient.Backend, maxBody int64, policy proxyAdmitPolicy, store func([]embedclient.Input, [][]float32)) {
	openai := strings.HasSuffix(r.URL.Path, "/embeddings")
	body, ok := readBody(w, r, maxBody)
	if !ok {
		return
	}
	var raw struct {
		Model      string         `json:"model"`
		Dimensions int            `json:"dimensions"`
		Encoding   string         `json:"encoding_format"`
		Inputs     jsontext.Value `json:"inputs"`
		Input      jsontext.Value `json:"input"`
		InputType  string         `json:"input_type"`
	}
	if err := json.Unmarshal(body, &raw, decodeOptions); err != nil {
		writeError(w, 400, "invalid_request", "invalid request")
		return
	}
	if raw.Model == "" || raw.Dimensions < 0 || (raw.Encoding != "" && raw.Encoding != "float" && raw.Encoding != "base64") {
		writeError(w, 400, "invalid_request", "invalid request")
		return
	}
	var inputs []embedclient.Input
	if openai {
		if len(raw.Input) == 0 {
			writeError(w, 400, "invalid_request", "invalid input")
			return
		}
		role := embedconfig.RoleDocument
		if raw.InputType == "query" {
			role = embedconfig.RoleQuery
		}
		var text *string
		if json.Unmarshal(raw.Input, &text, decodeOptions) == nil && text != nil {
			inputs = []embedclient.Input{{Role: role, Text: *text}}
		} else {
			dec := jsontext.NewDecoder(bytes.NewReader(raw.Input), decodeOptions)
			tok, err := dec.ReadToken()
			if err != nil || tok.Kind() != '[' {
				writeError(w, 400, "invalid_request", "invalid input")
				return
			}
			if dec.PeekKind() == ']' {
				writeError(w, 400, "invalid_request", "invalid request")
				return
			}
			if refusal := policy.checkMetadata(raw.Model, raw.Dimensions, ""); refusal != nil {
				writeError(w, refusal.status, refusal.code, refusal.message)
				return
			}
			for dec.PeekKind() != ']' {
				if policy.maxInputs > 0 && len(inputs) >= policy.maxInputs {
					if role == embedconfig.RoleDocument && !policy.allowDocuments {
						writeError(w, 403, "forbidden", "role not allowed")
						return
					}
					writeError(w, 413, "input_too_long", "too many inputs")
					return
				}
				var item *string
				if err := json.UnmarshalDecode(dec, &item, decodeOptions); err != nil || item == nil {
					writeError(w, 400, "invalid_request", "invalid input")
					return
				}
				inputs = append(inputs, embedclient.Input{Role: role, Text: *item})
			}
			if _, err := dec.ReadToken(); err != nil {
				writeError(w, 400, "invalid_request", "invalid input")
				return
			}
			if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
				writeError(w, 400, "invalid_request", "invalid input")
				return
			}
		}
		if refusal := policy.checkMetadata(raw.Model, raw.Dimensions, ""); refusal != nil {
			writeError(w, refusal.status, refusal.code, refusal.message)
			return
		}
		if failure := validateInputs(inputs); failure != nil {
			writeError(w, failure.status, failure.code, failure.message)
			return
		}
		if role == embedconfig.RoleDocument && !policy.allowDocuments {
			writeError(w, 403, "forbidden", "role not allowed")
			return
		}
		if policy.maxInputs > 0 && len(inputs) > policy.maxInputs {
			writeError(w, 413, "input_too_long", "too many inputs")
			return
		}
	} else {
		if len(raw.Inputs) == 0 {
			writeError(w, 400, "invalid_request", "invalid request")
			return
		}
		dec := jsontext.NewDecoder(bytes.NewReader(raw.Inputs), decodeOptions)
		tok, err := dec.ReadToken()
		if err != nil || tok.Kind() != '[' {
			writeError(w, 400, "invalid_request", "invalid request")
			return
		}
		if dec.PeekKind() == ']' {
			writeError(w, 400, "invalid_request", "invalid request")
			return
		}
		if refusal := policy.checkMetadata(raw.Model, raw.Dimensions, ""); refusal != nil {
			writeError(w, refusal.status, refusal.code, refusal.message)
			return
		}
		sawForbidden := false
		for dec.PeekKind() != ']' {
			if policy.maxInputs > 0 && len(inputs) >= policy.maxInputs {
				if sawForbidden || (!policy.allowDocuments && tailHasDocumentRole(dec)) {
					writeError(w, 403, "forbidden", "role not allowed")
					return
				}
				writeError(w, 413, "input_too_long", "too many inputs")
				return
			}
			var in embedclient.Input
			if err := json.UnmarshalDecode(dec, &in, decodeOptions); err != nil {
				writeError(w, 400, "invalid_request", "invalid request")
				return
			}
			if in.Validate() != nil {
				writeError(w, 400, "invalid_request", "invalid input")
				return
			}
			if in.Role == embedconfig.RoleDocument && !policy.allowDocuments {
				sawForbidden = true
			}
			inputs = append(inputs, in)
		}
		if _, err := dec.ReadToken(); err != nil {
			writeError(w, 400, "invalid_request", "invalid request")
			return
		}
		if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
			writeError(w, 400, "invalid_request", "invalid request")
			return
		}
		if sawForbidden {
			writeError(w, 403, "forbidden", "role not allowed")
			return
		}
	}
	if refusal := policy.checkRateLimit(); refusal != nil {
		writeError(w, refusal.status, refusal.code, refusal.message)
		return
	}
	serveKitEncoded(w, r, backend, kitRequest{
		Model:      raw.Model,
		Dimensions: policy.dimensions,
		Encoding:   raw.Encoding,
		Inputs:     inputs,
	}, openai, store)
}

// tailHasDocumentRole scans remaining elements of an opened JSON array in
// constant memory, reporting whether any object carries role=="document". It
// skips non-role field values without allocating them.
func tailHasDocumentRole(dec *jsontext.Decoder) bool {
	for dec.PeekKind() != ']' {
		if dec.PeekKind() != '{' {
			if dec.SkipValue() != nil {
				return false
			}
			continue
		}
		if _, err := dec.ReadToken(); err != nil {
			return false
		}
		var role embedconfig.Role
		for dec.PeekKind() != '}' {
			nameTok, err := dec.ReadToken()
			if err != nil {
				return false
			}
			if nameTok.Kind() == '"' && nameTok.String() == "role" {
				if dec.PeekKind() == '"' {
					valTok, err := dec.ReadToken()
					if err != nil {
						return false
					}
					role = embedconfig.Role(valTok.String())
					continue
				}
				role = ""
			}
			if dec.SkipValue() != nil {
				return false
			}
		}
		if _, err := dec.ReadToken(); err != nil {
			return false
		}
		if role == embedconfig.RoleDocument {
			return true
		}
	}
	return false
}

func serveKit(w http.ResponseWriter, r *http.Request, backend embedclient.Backend, maxBody int64, admit func(string, int, []embedclient.Input) (int, *admissionFailure), store func([]embedclient.Input, [][]float32)) {
	openai := strings.HasSuffix(r.URL.Path, "/embeddings")
	body, ok := readBody(w, r, maxBody)
	if !ok {
		return
	}
	var req kitRequest
	if err := json.Unmarshal(body, &req, decodeOptions); err != nil {
		writeError(w, 400, "invalid_request", "invalid request")
		return
	}
	if openai {
		req.Inputs = nil
		var texts []string
		var text *string
		if json.Unmarshal(req.Input, &text, decodeOptions) == nil && text != nil {
			texts = []string{*text}
		} else {
			var items []*string
			if err := json.Unmarshal(req.Input, &items, decodeOptions); err != nil {
				writeError(w, 400, "invalid_request", "invalid input")
				return
			}
			for _, item := range items {
				if item == nil {
					writeError(w, 400, "invalid_request", "invalid input")
					return
				}
				texts = append(texts, *item)
			}
		}
		role := embedconfig.RoleDocument
		if req.InputType == "query" {
			role = embedconfig.RoleQuery
		}
		for _, text := range texts {
			req.Inputs = append(req.Inputs, embedclient.Input{Role: role, Text: text})
		}
	}
	if req.Model == "" || len(req.Inputs) == 0 || req.Dimensions < 0 || (req.Encoding != "" && req.Encoding != "float" && req.Encoding != "base64") {
		writeError(w, 400, "invalid_request", "invalid request")
		return
	}
	if writeLimitError(w, r, reserve(r.Context(), len(req.Inputs), 0)) {
		return
	}
	dims, refusal := admit(req.Model, req.Dimensions, req.Inputs)
	if refusal != nil {
		writeError(w, refusal.status, refusal.code, refusal.message)
		return
	}
	req.Dimensions = dims
	serveKitEncoded(w, r, backend, req, openai, store)
}

func serveKitEncoded(w http.ResponseWriter, r *http.Request, backend embedclient.Backend, req kitRequest, openai bool, store func([]embedclient.Input, [][]float32)) {
	vectors, err := backend.Encode(r.Context(), req.Dimensions, req.Inputs)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		if writeLimitError(w, r, err) {
			return
		}
		if errors.Is(err, errPairJPEG) {
			writeError(w, 400, "invalid_request", "invalid JPEG preview")
			return
		}
		if errors.Is(err, errInvalidEmbedding) {
			writeError(w, 500, "internal_error", "invalid backend response")
			return
		}
		if errors.Is(err, embedclient.ErrInvalidDimensions) {
			writeError(w, 400, "invalid_request", "invalid dimensions")
			return
		}
		if _, ok := errors.AsType[*modelLoadError](err); ok {
			if local, ok := backend.(*Local); ok {
				_, _ = fmt.Fprintf(local.h.log, "inference failed: %v\n", err)
			} else if adapter, ok := backend.(localModelBackend); ok && adapter.local != nil {
				_, _ = fmt.Fprintf(adapter.local.h.log, "inference failed: %v\n", err)
			}
			writeError(w, 424, "model_unavailable", "model could not be loaded")
			return
		}
		if errors.Is(err, errNotEmbeddingModel) {
			writeError(w, 400, "invalid_request", err.Error())
			return
		}
		if errors.Is(err, embedmodel.ErrUnsupportedContent) {
			writeError(w, 415, "unsupported_content", "content is unsupported")
			return
		}
		if api, ok := errors.AsType[*embedclient.APIError](err); ok {
			switch {
			case api.Reason == embedclient.ReasonInputTooLong:
				writeError(w, 413, "input_too_long", "input too long")
				return
			case api.Reason == embedclient.ReasonContentPolicy:
				writeError(w, 400, "content_policy_violation", "content refused by policy")
				return
			case api.CredentialsRejected():
				writeError(w, 502, "upstream_credentials", "upstream credentials rejected")
				return
			case api.StatusCode == http.StatusTooManyRequests:
				if api.RetryAfter > 0 {
					// Round up, but keep whole seconds representable in older
					// clients that convert the header directly to a duration.
					seconds := 1 + int64((api.RetryAfter-1)/time.Second)
					const maxSeconds = math.MaxInt64 / int64(time.Second)
					w.Header().Set("Retry-After", strconv.FormatInt(min(seconds, maxSeconds), 10))
				}
				code, message := "rate_limited", "upstream rate limited"
				if api.Reason == embedclient.ReasonQuotaExhausted {
					code, message = "insufficient_quota", "upstream quota exhausted"
				}
				writeError(w, 429, code, message)
				return
			case api.Reason == embedclient.ReasonInvalidRequest || api.StatusCode >= 400 && api.StatusCode < 500 && !api.Retryable():
				writeError(w, 400, "invalid_request", "upstream request invalid")
				return
			}
		}
		writeError(w, 503, "unavailable", "embedding failed")
		return
	}
	if len(vectors) != len(req.Inputs) || !validVectors(vectors, req.Dimensions) {
		writeError(w, 500, "internal_error", "invalid backend response")
		return
	}
	if store != nil {
		store(req.Inputs, vectors)
	}
	data := make([]item, len(vectors))
	for i, v := range vectors {
		data[i] = item{Index: i, Embedding: encodeEmbedding(v, req.Encoding)}
		if openai {
			data[i].Object = "embedding"
		}
	}
	if local, model := localBackend(backend); local != nil {
		if hint := local.h.batchItemsHint(model); hint > 0 {
			w.Header().Set(embedclient.BatchItemsHeader, strconv.Itoa(hint))
		}
	}
	w.Header().Set("Content-Type", "application/json")
	out := kitResponse{Model: req.Model, Data: data}
	if openai {
		out.Object = "list"
	}
	_ = json.MarshalWrite(w, out)
}

func readBody(w http.ResponseWriter, r *http.Request, maxBody int64) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			message := "request exceeds 64 MiB"
			if maxBody < maxRequestBody {
				message = "request exceeds byte limit"
			}
			writeError(w, 413, "input_too_long", message)
		} else {
			writeError(w, 400, "invalid_request", "could not read body")
		}
		return nil, false
	}
	return body, true
}

func validVector(v []float32, dims int) bool {
	if len(v) == 0 || (dims > 0 && len(v) != dims) {
		return false
	}
	nonzero := false
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return false
		}
		if x != 0 {
			nonzero = true
		}
	}
	return nonzero
}

func validVectors(vectors [][]float32, dims int) bool {
	for _, v := range vectors {
		if !validVector(v, dims) {
			return false
		}
	}
	return true
}
