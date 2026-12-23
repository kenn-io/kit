package embedclient_test

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
)

// independentService implements the wire contract independently of the server.
func independentService(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, code string) {
		w.WriteHeader(status)
		if err := json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": code}}); err != nil {
			return
		}
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		fail(405, "method_not_allowed")
		return
	}
	var req struct {
		Model      string `json:"model"`
		Dimensions int    `json:"dimensions"`
		Encoding   string `json:"encoding_format"`
		Inputs     []struct {
			Role      string `json:"role"`
			Text      string `json:"text"`
			MediaType string `json:"media_type"`
			Data      []byte `json:"data"`
		} `json:"inputs"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || req.Model == "" || len(req.Inputs) == 0 {
		fail(400, "invalid_request")
		return
	}
	if req.Model != "example" {
		fail(404, "model_not_found")
		return
	}
	for _, in := range req.Inputs {
		if in.Role != "query" && in.Role != "document" {
			fail(400, "invalid_request")
			return
		}
		if (in.Text != "" && (in.MediaType != "" || len(in.Data) > 0)) || (in.Text == "" && (in.MediaType == "" || len(in.Data) == 0)) {
			fail(400, "invalid_request")
			return
		}
		if in.MediaType != "" {
			fail(415, "unsupported_content")
			return
		}
	}
	data := make([]map[string]any, len(req.Inputs))
	for i := range data {
		var vec any = []float32{0.6, 0.8}
		if len(data) == 1 {
			vec = []float32{0.60005, 0.79996} // GPU rounding differs between batch sizes.
		}
		if req.Encoding == "base64" {
			var raw [8]byte
			binary.LittleEndian.PutUint32(raw[:4], math.Float32bits(0.6))
			binary.LittleEndian.PutUint32(raw[4:], math.Float32bits(0.8))
			vec = base64.StdEncoding.EncodeToString(raw[:])
		}
		data[i] = map[string]any{"index": i, "embedding": vec}
	}
	if err := json.NewEncoder(w).Encode(map[string]any{"model": req.Model, "data": data}); err != nil {
		return
	}
}

func TestKitCheckIndependentService(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(independentService))
	t.Cleanup(server.Close)
	assert.Empty(t, embedclient.Check(t.Context(), embedclient.CheckOptions{BaseURL: server.URL, Model: "example", Dimensions: 2}))
}

func TestKitCheckRequiresGuidance(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		clear     bool
		oversized bool
		want      string
	}{
		{"missing model", http.StatusNotFound, true, false, "model not found requires guidance"},
		{"missing media", http.StatusUnsupportedMediaType, true, false, "unsupported content requires usable guidance"},
		{"oversized model", http.StatusNotFound, false, true, "error body exceeds 4096 bytes"},
		{"oversized unrelated", http.StatusBadRequest, false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				recorded := httptest.NewRecorder()
				independentService(recorded, r)
				maps.Copy(w.Header(), recorded.Header())
				w.WriteHeader(recorded.Code)
				body := recorded.Body.String()
				if recorded.Code == tc.status {
					if tc.clear {
						body = strings.ReplaceAll(body, `"message":"model_not_found"`, `"message":""`)
						body = strings.ReplaceAll(body, `"message":"unsupported_content"`, `"message":""`)
					}
					if tc.oversized {
						body += strings.Repeat(" ", 4096)
					}
				}
				_, _ = io.WriteString(w, body)
			}))
			t.Cleanup(server.Close)
			failures := embedclient.Check(t.Context(), embedclient.CheckOptions{BaseURL: server.URL, Model: "example", Dimensions: 2})
			if tc.want == "" {
				assert.Empty(t, failures)
			} else {
				require.NotEmpty(t, failures)
				assert.ErrorContains(t, errors.Join(failures...), tc.want)
			}
		})
	}
}

func TestKitCheckRejectsFaultyIndependentServices(t *testing.T) {
	for _, kind := range []string{"batch consistency", "batch encoding", "zero", "index", "size"} {
		t.Run(kind, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body bytes.Buffer
				_, _ = body.ReadFrom(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(body.Bytes()))
				var req struct {
					Encoding string            `json:"encoding_format"`
					Inputs   []json.RawMessage `json:"inputs"`
				}
				_ = json.Unmarshal(body.Bytes(), &req)
				response := httptest.NewRecorder()
				independentService(response, r)
				if response.Code != 200 {
					maps.Copy(w.Header(), response.Header())
					w.WriteHeader(response.Code)
					_, _ = w.Write(response.Body.Bytes())
					return
				}
				var out struct {
					Model string           `json:"model"`
					Data  []map[string]any `json:"data"`
				}
				_ = json.Unmarshal(response.Body.Bytes(), &out)
				switch kind {
				case "batch consistency":
					w.Header().Set(embedclient.BatchItemsHeader, "1")
					if req.Encoding == "float" && len(req.Inputs) > 1 {
						out.Data[0]["embedding"] = []float32{0.8, 0.6}
					}
				case "batch encoding":
					if req.Encoding == "base64" && len(req.Inputs) > 1 {
						out.Data[1]["embedding"] = []float32{0.6, 0.8}
					}
				case "zero":
					out.Data[0]["embedding"] = []float32{0, 0}
				case "index":
					out.Data[0]["index"] = 99
				case "size":
					out.Data[0]["embedding"] = []float32{1}
				}
				_ = json.NewEncoder(w).Encode(out)
			}))
			t.Cleanup(server.Close)
			failures := embedclient.Check(t.Context(), embedclient.CheckOptions{BaseURL: server.URL, Model: "example", Dimensions: 2})
			assert.NotEmpty(t, failures)
			if kind == "batch consistency" {
				assert.ErrorContains(t, errors.Join(failures...), kind)
			}
		})
	}
}

func TestKitCheckRejectsInvalidPayloadAcceptance(t *testing.T) {
	for _, tc := range []struct {
		name, rule string
		accepts    func(map[string]any) bool
	}{
		{"both payloads", "both payloads", func(in map[string]any) bool { return in["text"] != nil && in["media_type"] != nil && in["data"] != nil }},
		{"neither payload", "missing payload", func(in map[string]any) bool { return in["text"] == nil && in["media_type"] == nil && in["data"] == nil }},
		{"media without data", "missing media data", func(in map[string]any) bool { return in["media_type"] != nil && in["data"] == nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body bytes.Buffer
				_, _ = body.ReadFrom(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(body.Bytes()))
				var req struct {
					Model  string           `json:"model"`
					Inputs []map[string]any `json:"inputs"`
				}
				if json.Unmarshal(body.Bytes(), &req) == nil && req.Model == "example" && len(req.Inputs) == 1 && tc.accepts(req.Inputs[0]) {
					_ = json.NewEncoder(w).Encode(map[string]any{"model": "example", "data": []any{map[string]any{"index": 0, "embedding": []float32{0.6, 0.8}}}})
					return
				}
				independentService(w, r)
			}))
			t.Cleanup(server.Close)
			failures := embedclient.Check(t.Context(), embedclient.CheckOptions{BaseURL: server.URL, Model: "example", Dimensions: 2})
			found := false
			for _, err := range failures {
				if strings.Contains(err.Error(), tc.rule) {
					found = true
				}
			}
			assert.True(t, found, "failures: %v", failures)
		})
	}
}

func TestKitCheckRequiresIndexesAnd200(t *testing.T) {
	for _, kind := range []string{"missing-index", "missing-one-index", "duplicate-index", "out-of-range-index", "status-201", "singleton-index", "media-index", "singleton-201"} {
		t.Run(kind, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body bytes.Buffer
				_, _ = body.ReadFrom(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(body.Bytes()))
				var req struct {
					Inputs []map[string]any `json:"inputs"`
				}
				_ = json.Unmarshal(body.Bytes(), &req)
				response := httptest.NewRecorder()
				independentService(response, r)
				media := len(req.Inputs) == 1 && req.Inputs[0]["media_type"] != nil && req.Inputs[0]["data"] != nil
				if media && kind == "media-index" {
					_ = json.NewEncoder(w).Encode(map[string]any{"model": "example", "data": []any{map[string]any{"embedding": []float32{0.6, 0.8}}}})
					return
				}
				if response.Code != 200 {
					maps.Copy(w.Header(), response.Header())
					w.WriteHeader(response.Code)
					_, _ = w.Write(response.Body.Bytes())
					return
				}
				var result struct {
					Model string           `json:"model"`
					Data  []map[string]any `json:"data"`
				}
				_ = json.Unmarshal(response.Body.Bytes(), &result)
				switch kind {
				case "missing-index":
					for _, item := range result.Data {
						delete(item, "index")
					}
				case "missing-one-index":
					delete(result.Data[0], "index")
				case "duplicate-index":
					if len(result.Data) > 1 {
						result.Data[1]["index"] = result.Data[0]["index"]
					}
				case "out-of-range-index":
					result.Data[0]["index"] = len(result.Data)
				case "status-201":
					w.WriteHeader(http.StatusCreated)
				case "singleton-index":
					if len(result.Data) == 1 {
						delete(result.Data[0], "index")
					}
				case "singleton-201":
					if len(result.Data) == 1 {
						w.WriteHeader(http.StatusCreated)
					}
				}
				_ = json.NewEncoder(w).Encode(result)
			}))
			t.Cleanup(server.Close)
			failures := embedclient.Check(t.Context(), embedclient.CheckOptions{BaseURL: server.URL, Model: "example", Dimensions: 2})
			require.NotEmpty(t, failures)
			want := "response indexes"
			if kind == "status-201" || kind == "singleton-201" {
				want = "expected status 200, got 201"
			}
			assert.Contains(t, fmt.Sprint(failures), want)
		})
	}
}

func TestKitCheckValidPNG(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) {
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var req struct {
			Inputs []embedclient.Input `json:"inputs"`
		}
		_ = json.Unmarshal(body, &req)
		if len(req.Inputs) == 1 && req.Inputs[0].MediaType == "image/png" && req.Inputs[0].Text == "" && len(req.Inputs[0].Data) > 0 {
			_, err := png.Decode(bytes.NewReader(req.Inputs[0].Data))
			if err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "example", "data": []any{map[string]any{"index": 0, "embedding": []float32{0.6, 0.8}}}})
			return
		}
		independentService(w, r)
	}))
	t.Cleanup(server.Close)
	assert.Empty(t, embedclient.Check(t.Context(), embedclient.CheckOptions{BaseURL: server.URL, Model: "example", Dimensions: 2}))
}

func TestKitCheckToleratesFloatRounding(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body bytes.Buffer
		_, _ = body.ReadFrom(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body.Bytes()))
		var req struct {
			Encoding string            `json:"encoding_format"`
			Inputs   []json.RawMessage `json:"inputs"`
		}
		_ = json.Unmarshal(body.Bytes(), &req)
		response := httptest.NewRecorder()
		independentService(response, r)
		if response.Code != 200 {
			maps.Copy(w.Header(), response.Header())
			w.WriteHeader(response.Code)
			_, _ = w.Write(response.Body.Bytes())
			return
		}
		var result struct {
			Model string           `json:"model"`
			Data  []map[string]any `json:"data"`
		}
		_ = json.Unmarshal(response.Body.Bytes(), &result)
		if len(req.Inputs) > 1 && req.Encoding == "float" {
			result.Data[0]["embedding"] = []float32{0.600001, 0.8}
		}
		_ = json.NewEncoder(w).Encode(result)
	}))
	t.Cleanup(server.Close)
	assert.Empty(t, embedclient.Check(t.Context(), embedclient.CheckOptions{BaseURL: server.URL, Model: "example", Dimensions: 2}))
}
