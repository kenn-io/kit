package embedserver

import (
	"bytes"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
)

type proxyAdmitPolicy struct {
	model          string
	dimensions     int
	space          string
	allowDocuments bool
	maxInputs      int
	requests       RequestLimiter
}

func (p proxyAdmitPolicy) checkMetadata(name string, dims int, vectorSpace string) *admissionFailure {
	if name != p.model {
		return &admissionFailure{404, "model_not_found", "model not found"}
	}
	if dims != 0 && dims != p.dimensions {
		return &admissionFailure{400, "invalid_request", "invalid dimensions"}
	}
	if vectorSpace != "" && vectorSpace != p.space {
		return &admissionFailure{400, "invalid_request", "invalid vector space"}
	}
	return nil
}

func (p proxyAdmitPolicy) checkRateLimit() *admissionFailure {
	if p.requests != nil && !p.requests.Allow() {
		return &admissionFailure{429, "rate_limited", "request rate exceeded"}
	}
	return nil
}

func serveLookup(w http.ResponseWriter, r *http.Request, maxBody int64, scope, space string, cache VectorCache, policy proxyAdmitPolicy) {
	body, ok := readBody(w, r, maxBody)
	if !ok {
		return
	}
	var req struct {
		Model       string         `json:"model"`
		Dimensions  int            `json:"dimensions"`
		VectorSpace string         `json:"vector_space"`
		Encoding    string         `json:"encoding_format"`
		Inputs      jsontext.Value `json:"inputs"`
	}
	if json.Unmarshal(body, &req, decodeOptions) != nil || req.Model == "" || req.Dimensions < 0 || len(req.Inputs) == 0 || (req.Encoding != "" && req.Encoding != "float" && req.Encoding != "base64") {
		writeError(w, 400, "invalid_request", "invalid request")
		return
	}
	dec := jsontext.NewDecoder(bytes.NewReader(req.Inputs), decodeOptions)
	tok, err := dec.ReadToken()
	if err != nil || tok.Kind() != '[' {
		writeError(w, 400, "invalid_request", "invalid request")
		return
	}
	if dec.PeekKind() == ']' {
		writeError(w, 400, "invalid_request", "invalid request")
		return
	}
	if refusal := policy.checkMetadata(req.Model, req.Dimensions, req.VectorSpace); refusal != nil {
		writeError(w, refusal.status, refusal.code, refusal.message)
		return
	}
	var keys []VectorKey
	sawForbidden := false
	for dec.PeekKind() != ']' {
		if policy.maxInputs > 0 && len(keys) >= policy.maxInputs {
			if sawForbidden || (!policy.allowDocuments && tailHasDocumentRole(dec)) {
				writeError(w, 403, "forbidden", "role not allowed")
				return
			}
			writeError(w, 413, "input_too_long", "too many inputs")
			return
		}
		var in embedclient.LookupInput
		if err := json.UnmarshalDecode(dec, &in, decodeOptions); err != nil {
			writeError(w, 400, "invalid_request", "invalid request")
			return
		}
		if in.Role != embedconfig.RoleQuery && in.Role != embedconfig.RoleDocument {
			writeError(w, 400, "invalid_request", "invalid input role")
			return
		}
		i := len(keys)
		if len(in.SHA256) != 64 || strings.ToLower(in.SHA256) != in.SHA256 {
			writeError(w, 400, "invalid_request", fmt.Sprintf("invalid sha256 at input %d", i))
			return
		}
		key := VectorKey{Scope: scope, Space: space, Role: in.Role}
		if _, err := hex.Decode(key.SHA256[:], []byte(in.SHA256)); err != nil {
			writeError(w, 400, "invalid_request", fmt.Sprintf("invalid sha256 at input %d", i))
			return
		}
		if in.Role == embedconfig.RoleDocument && !policy.allowDocuments {
			sawForbidden = true
		}
		keys = append(keys, key)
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
	if refusal := policy.checkRateLimit(); refusal != nil {
		writeError(w, refusal.status, refusal.code, refusal.message)
		return
	}
	dims := policy.dimensions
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
