package embedserver

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	jsonv1 "encoding/json"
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

// Local runs the built-in text model without starting an HTTP service.
type Local struct {
	h *handler
}

// NewLocal opens the model engine. The caller must close it after calls finish.
func NewLocal(ctx context.Context, dir, library string) (*Local, error) {
	e, err := loadModels(ctx, dir, library)
	if err != nil {
		return nil, err
	}
	return newLocal(e), nil
}

func newLocal(e engine) *Local {
	h := &handler{engine: e, gate: make(chan struct{}, 1), previews: make(chan struct{}, 1), log: io.Discard}
	if b, ok := e.(batchEngine); ok {
		h.batches = make(map[string]*batcher)
		names := []string{embedassets.TextModel}
		if m, ok := e.(*models); ok {
			names = nil
			for name := range m.textSlots {
				names = append(names, name)
			}
		}
		for _, name := range names {
			h.batches[name] = newBatcher(context.Background(), b, name)
		}
	}
	return &Local{h: h}
}

// Close releases the model engine after active calls finish.
func (l *Local) Close() error {
	l.h.gate <- struct{}{}
	defer func() { <-l.h.gate }()
	for _, b := range l.h.batches {
		b.close()
	}
	return l.h.engine.Close()
}

// Encode encodes text as given. The built-in model does not support media.
func (l *Local) Encode(ctx context.Context, dims int, inputs []embedclient.Input) ([][]float32, error) {
	return l.encode(ctx, embedassets.TextModel, dims, inputs)
}

// modelBackend directs requests to one model while Local owns the engine.
type modelBackend struct {
	local *Local
	name  string
}

func (b modelBackend) Encode(ctx context.Context, dims int, inputs []embedclient.Input) ([][]float32, error) {
	return b.local.encode(ctx, b.name, dims, inputs)
}

func (l *Local) encode(ctx context.Context, name string, dims int, inputs []embedclient.Input) ([][]float32, error) {
	spec, ok := embedassets.LookupModel(name)
	if !ok || spec.Text == nil || !spec.Text.ValidDimensions(dims) {
		return nil, embedclient.ErrInvalidDimensions
	}
	if dims == 0 {
		dims = spec.Text.Dimensions
	}
	if err := validateLocalInputs(inputs); err != nil {
		return nil, err
	}
	texts := make([]string, len(inputs))
	for i, input := range inputs {
		texts[i] = input.Text
	}
	out, _, err := l.h.embedAllFor(ctx, spec.Name, texts)
	if err != nil {
		return nil, err
	}
	for i, v := range out {
		out[i] = normalizeDimensions(v, dims)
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

func normalizeDimensions(v []float32, dims int) []float32 {
	v = v[:dims]
	var squared float64
	for _, x := range v {
		squared += float64(x) * float64(x)
	}
	if norm := math.Sqrt(squared); norm > 0 {
		for i, x := range v {
			v[i] = float32(float64(x) / norm)
		}
	}
	return v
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
	return handlerForModels(func(name string) embedclient.Backend {
		if local, ok := backend.(*Local); ok {
			spec, _ := embedassets.LookupModel(name)
			return modelBackend{local: local, name: spec.Name}
		}
		return backend
	}, models)
}

func handlerForModels(backend func(string) embedclient.Backend, models []string) http.Handler {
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

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, map[string]any{"error": map[string]string{"code": code, "message": message}})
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

func serveKit(w http.ResponseWriter, r *http.Request, backendFor func(string) embedclient.Backend, maxBody int64, admit func(string, int, []embedclient.Input) (int, *admissionFailure), store func([]embedclient.Input, [][]float32)) {
	openai := strings.HasSuffix(r.URL.Path, "/embeddings")
	body, ok := readBody(w, r, maxBody)
	if !ok {
		return
	}
	var req struct {
		Model      string              `json:"model"`
		Dimensions int                 `json:"dimensions"`
		Encoding   string              `json:"encoding_format"`
		Inputs     []embedclient.Input `json:"inputs"`
		Input      jsonv1.RawMessage   `json:"input"`
		InputType  string              `json:"input_type"`
	}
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
	dims, refusal := admit(req.Model, req.Dimensions, req.Inputs)
	if refusal != nil {
		writeError(w, refusal.status, refusal.code, refusal.message)
		return
	}
	req.Dimensions = dims
	backend := backendFor(req.Model)
	vectors, err := backend.Encode(r.Context(), req.Dimensions, req.Inputs)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		if errors.Is(err, embedclient.ErrInvalidDimensions) {
			writeError(w, 400, "invalid_request", "invalid dimensions")
			return
		}
		if errors.Is(err, embedmodel.ErrUnsupportedContent) {
			writeError(w, 415, "unsupported_content", "content is unsupported")
			return
		}
		if _, ok := errors.AsType[*modelLoadError](err); ok {
			if local := backendLocal(backend); local != nil {
				_, _ = fmt.Fprintf(local.h.log, "inference failed: %v\n", err)
			}
			writeError(w, 424, "model_unavailable", "model could not be loaded")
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
					w.Header().Set("Retry-After", strconv.FormatInt(int64((api.RetryAfter+time.Second-1)/time.Second), 10))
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
	if local := backendLocal(backend); local != nil {
		name := embedassets.TextModel
		if b, ok := backend.(modelBackend); ok {
			name = b.name
		}
		if hint := local.h.modelBatchItemsHint(name); hint > 0 {
			w.Header().Set(embedclient.BatchItemsHeader, strconv.Itoa(hint))
		}
	}
	w.Header().Set("Content-Type", "application/json")
	out := map[string]any{"model": req.Model, "data": data}
	if openai {
		out["object"] = "list"
	}
	_ = json.MarshalWrite(w, out)
}

func backendLocal(backend embedclient.Backend) *Local {
	switch b := backend.(type) {
	case *Local:
		return b
	case modelBackend:
		return b.local
	default:
		return nil
	}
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
