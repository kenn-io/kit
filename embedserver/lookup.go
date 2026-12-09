package embedserver

import (
	"encoding/hex"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"strings"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
)

func serveLookup(w http.ResponseWriter, r *http.Request, maxBody int64, scope, space string, cache VectorCache, admit func(string, int, string, []embedclient.Input, func() *admissionFailure) (int, *admissionFailure)) {
	body, ok := readBody(w, r, maxBody)
	if !ok {
		return
	}
	var req struct {
		Model       string                    `json:"model"`
		Dimensions  int                       `json:"dimensions"`
		VectorSpace string                    `json:"vector_space"`
		Encoding    string                    `json:"encoding_format"`
		Inputs      []embedclient.LookupInput `json:"inputs"`
	}
	if json.Unmarshal(body, &req, decodeOptions) != nil || req.Model == "" || req.Dimensions < 0 || len(req.Inputs) == 0 || (req.Encoding != "" && req.Encoding != "float" && req.Encoding != "base64") {
		writeError(w, 400, "invalid_request", "invalid request")
		return
	}
	inputs := make([]embedclient.Input, len(req.Inputs))
	keys := make([]VectorKey, len(req.Inputs))
	for i, in := range req.Inputs {
		inputs[i].Role = in.Role
		keys[i] = VectorKey{Scope: scope, Space: space, Role: in.Role}
	}
	dims, refusal := admit(req.Model, req.Dimensions, req.VectorSpace, inputs, func() *admissionFailure {
		for i, in := range req.Inputs {
			if in.Role != embedconfig.RoleQuery && in.Role != embedconfig.RoleDocument {
				return &admissionFailure{400, "invalid_request", "invalid input role"}
			}
			if len(in.SHA256) != 64 || strings.ToLower(in.SHA256) != in.SHA256 {
				return &admissionFailure{400, "invalid_request", fmt.Sprintf("invalid sha256 at input %d", i)}
			}
			if _, err := hex.Decode(keys[i].SHA256[:], []byte(in.SHA256)); err != nil {
				return &admissionFailure{400, "invalid_request", fmt.Sprintf("invalid sha256 at input %d", i)}
			}
		}
		return nil
	})
	if refusal != nil {
		writeError(w, refusal.status, refusal.code, refusal.message)
		return
	}
	vectors, err := cache.Lookup(r.Context(), keys)
	if err != nil {
		if r.Context().Err() == nil {
			writeError(w, 503, "unavailable", "lookup failed")
		}
		return
	}
	if len(vectors) != len(keys) {
		writeError(w, 500, "internal_error", "invalid cache response")
		return
	}
	data := make([]item, 0, len(vectors))
	missing := make([]int, 0)
	for i, v := range vectors {
		if v == nil {
			missing = append(missing, i)
			continue
		}
		if !validVector(v, dims) {
			writeError(w, 500, "internal_error", "invalid cache response")
			return
		}
		data = append(data, item{Index: i, Embedding: encodeEmbedding(v, req.Encoding)})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, map[string]any{"model": req.Model, "data": data, "missing": missing})
}
