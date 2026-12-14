package embedserver

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/internal/embedassets"
)

// Ollama decodes requests with v1 semantics, replacing invalid UTF-8 and lone
// surrogates with U+FFFD and keeping the last duplicate member.
var decodeOptions = jsonv2.JoinOptions(jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))

type handler struct {
	pairs    map[string]modelPair
	engine   engine
	gate     chan struct{}
	previews chan struct{}
	log      io.Writer
	// batches runs text for single-model test engines that implement batchEngine;
	// multi-model *models manages a per-model batcher inside each textSlot.
	batches *batcher
}

type batchHintEngine interface {
	// batchItemsHint returns the batch size to advertise for requests to the
	// named model, or zero for no hint.
	batchItemsHint(model string) int
}

func (h *handler) batchItemsHint(model string) int {
	if hint, ok := h.engine.(batchHintEngine); ok {
		return hint.batchItemsHint(model)
	}
	return 0
}

type request struct {
	Model      string          `json:"model"`
	Input      json.RawMessage `json:"input"`
	Dimensions int             `json:"dimensions"`
	Encoding   string          `json:"encoding_format"`
}
type item struct {
	Object    string `json:"object"`
	Index     int    `json:"index"`
	Embedding any    `json:"embedding"`
}
type usage struct {
	Prompt int `json:"prompt_tokens"`
	Total  int `json:"total_tokens"`
}
type response struct {
	Object string `json:"object"`
	Data   []item `json:"data"`
	Model  string `json:"model"`
	Usage  usage  `json:"usage"`
}

// multiModelEngine is implemented by *models to load and embed arbitrary GGUF
// models by name with model-derived dimensions.
type multiModelEngine interface {
	embedAllFor(ctx context.Context, name string, dims int, inputs []string) ([][]float32, []int, int, error)
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<20))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			http.Error(w, "request exceeds 64 MiB", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "could not read request body", http.StatusBadRequest)
		}
		return
	}
	var req request
	if err := jsonv2.Unmarshal(body, &req, decodeOptions); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	if _, local, err := embedassets.LocalModelPath(req.Model); local && err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// An empty model means the server's default text model.
	if req.Model != "" && !embedassets.ValidTextModelName(req.Model) {
		http.Error(w, "model not found", http.StatusNotFound)
		return
	}
	var inputs []string
	var text *string
	if jsonv2.Unmarshal(req.Input, &text, decodeOptions) == nil && text != nil {
		inputs = []string{*text}
	} else {
		var texts []*string
		if err := jsonv2.Unmarshal(req.Input, &texts, decodeOptions); err != nil {
			http.Error(w, "input must be a string or string array", http.StatusBadRequest)
			return
		}
		for _, text := range texts {
			if text == nil {
				http.Error(w, "input must contain strings", http.StatusBadRequest)
				return
			}
			inputs = append(inputs, *text)
		}
	}
	if len(inputs) == 0 {
		http.Error(w, "input must contain at least one string", http.StatusBadRequest)
		return
	}
	if req.Dimensions < 0 {
		http.Error(w, "dimensions must be non-negative", http.StatusBadRequest)
		return
	}
	if req.Encoding != "" && req.Encoding != "float" && req.Encoding != "base64" {
		http.Error(w, "encoding_format must be float or base64", http.StatusBadRequest)
		return
	}
	if writeLimitError(w, r, reserve(r.Context(), len(inputs), 0)) {
		return
	}
	out, err := h.embeddings(r.Context(), req, inputs)
	if err != nil {
		if errors.Is(err, context.Canceled) || writeLimitError(w, r, err) {
			return
		}
		if dimErr, ok := errors.AsType[*invalidDimensionsError](err); ok {
			http.Error(w, dimErr.Error(), http.StatusBadRequest)
			return
		}
		if errors.Is(err, errNotEmbeddingModel) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if h.log != nil {
			_, _ = fmt.Fprintf(h.log, "inference failed: %v\n", err)
		}
		if load, ok := errors.AsType[*modelLoadError](err); ok {
			http.Error(w, load.Error(), http.StatusFailedDependency)
		} else {
			http.Error(w, "inference failed", http.StatusInternalServerError)
		}
		return
	}
	data, err := jsonv2.Marshal(out)
	if err != nil {
		http.Error(w, "encode failed", http.StatusInternalServerError)
		return
	}
	if hint := h.batchItemsHint(req.Model); hint > 0 {
		w.Header().Set(embedclient.BatchItemsHeader, strconv.Itoa(hint))
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func (h *handler) embeddings(ctx context.Context, req request, inputs []string) (response, error) {
	model := req.Model
	if m, ok := h.engine.(*models); ok && model == "" {
		// Report the default that served a request naming no model.
		model = m.defaultModel
	}
	out := response{Object: "list", Model: model, Data: make([]item, len(inputs))}
	vectors, tokens, _, err := h.embedAllFor(ctx, req.Model, req.Dimensions, inputs)
	if err != nil {
		return out, err
	}
	for i, vector := range vectors {
		embedding := encodeEmbedding(vector, req.Encoding)
		out.Data[i] = item{Object: "embedding", Index: i, Embedding: embedding}
		out.Usage.Prompt += tokens[i]
		out.Usage.Total += tokens[i]
	}
	return out, nil
}

func (h *handler) embedAllFor(ctx context.Context, modelName string, dims int, inputs []string) ([][]float32, []int, int, error) {
	if multi, ok := h.engine.(multiModelEngine); ok {
		return multi.embedAllFor(ctx, modelName, dims, inputs)
	}
	if sized, ok := h.engine.(interface{ dimensions() int }); ok {
		maxDims := sized.dimensions()
		if dims > maxDims {
			return nil, nil, maxDims, &invalidDimensionsError{max: maxDims}
		}
		if dims == 0 {
			dims = maxDims
		}
	}
	vectors, tokens, err := h.embedAll(ctx, inputs)
	if err != nil {
		return nil, nil, 0, err
	}
	if len(vectors) > 0 {
		maxDims := len(vectors[0])
		if dims == 0 {
			dims = maxDims
		} else if dims > maxDims {
			return nil, nil, maxDims, &invalidDimensionsError{max: maxDims}
		}
	}
	if err := normalizeVectors(vectors, dims, false); err != nil {
		return nil, nil, 0, err
	}
	return vectors, tokens, dims, nil
}

// embedAll returns one vector and token count per input for single-model
// engines. Multi-model *models runs through embedAllFor and per-model batchers.
func (h *handler) embedAll(ctx context.Context, inputs []string) ([][]float32, []int, error) {
	tokens := make([]int, len(inputs))
	if h.batches == nil {
		vectors := make([][]float32, len(inputs))
		for i, text := range inputs {
			v, n, err := h.embed(ctx, text)
			if err != nil {
				return nil, nil, err
			}
			vectors[i], tokens[i] = v, n
		}
		return vectors, tokens, nil
	}
	ids := make([][]int, len(inputs))
	for i, text := range inputs {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		encoded, err := h.batches.engine.tokenize(ctx, text)
		if err != nil {
			return nil, nil, err
		}
		ids[i], tokens[i] = encoded, len(encoded)
	}
	vectors, err := h.batches.embed(ctx, ids)
	return vectors, tokens, err
}

// embed holds the gate for one input.
func (h *handler) embed(ctx context.Context, text string) ([]float32, int, error) {
	select {
	case h.gate <- struct{}{}:
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
	defer func() { <-h.gate }()
	return h.engine.embed(ctx, text)
}
