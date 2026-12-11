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
	engine   engine
	gate     chan struct{}
	previews chan struct{}
	log      io.Writer
	// batches runs text for engines that batch; it is nil for the others.
	batches      *batcher
	modelBatches map[string]*batcher
}

type batchHintEngine interface {
	batchItemsHint() int
}

func (h *handler) batchItemsHint() int {
	if hint, ok := h.engine.(batchHintEngine); ok {
		return hint.batchItemsHint()
	}
	return 0
}

func (h *handler) modelBatchItemsHint(name string) int {
	if m, ok := h.engine.(*models); ok {
		return m.batchItemsHintFor(name)
	}
	return h.batchItemsHint()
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
	spec, ok := embedassets.LookupModel(req.Model)
	if !ok || spec.Kind != embedassets.ModelKindText || spec.Text == nil {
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
	if !spec.Text.ValidDimensions(req.Dimensions) {
		http.Error(w, fmt.Sprintf("dimensions must be between 0 and %d", spec.Text.Dimensions), http.StatusBadRequest)
		return
	}
	if req.Encoding != "" && req.Encoding != "float" && req.Encoding != "base64" {
		http.Error(w, "encoding_format must be float or base64", http.StatusBadRequest)
		return
	}
	if req.Dimensions == 0 {
		req.Dimensions = spec.Text.Dimensions
	}
	out, err := h.embeddings(r.Context(), req, inputs)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		_, _ = fmt.Fprintf(h.log, "inference failed: %v\n", err)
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
	if hint := h.modelBatchItemsHint(spec.Name); hint > 0 {
		w.Header().Set(embedclient.BatchItemsHeader, strconv.Itoa(hint))
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func (h *handler) embeddings(ctx context.Context, req request, inputs []string) (response, error) {
	out := response{Object: "list", Model: req.Model, Data: make([]item, len(inputs))}
	spec, _ := embedassets.LookupModel(req.Model)
	vectors, tokens, err := h.embedAllFor(ctx, spec.Name, inputs)
	if err != nil {
		return out, err
	}
	for i, vector := range vectors {
		vector = normalizeDimensions(vector, req.Dimensions)
		embedding := encodeEmbedding(vector, req.Encoding)
		out.Data[i] = item{Object: "embedding", Index: i, Embedding: embedding}
		out.Usage.Prompt += tokens[i]
		out.Usage.Total += tokens[i]
	}
	return out, nil
}

// embedAll returns one vector and token count per input. Batching engines
// share one queue across requests; other engines take the gate per input,
// so other requests run between batch items.
func (h *handler) embedAll(ctx context.Context, inputs []string) ([][]float32, []int, error) {
	return h.embedAllFor(ctx, embedassets.TextModel, inputs)
}

func (h *handler) embedAllFor(ctx context.Context, name string, inputs []string) ([][]float32, []int, error) {
	tokens := make([]int, len(inputs))
	batches := h.batches
	if h.modelBatches != nil {
		batches = h.modelBatches[name]
	}
	if batches == nil {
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
		encoded, err := batches.engine.tokenize(ctx, text)
		if err != nil {
			return nil, nil, err
		}
		ids[i], tokens[i] = encoded, len(encoded)
	}
	vectors, err := batches.embed(ctx, ids)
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
