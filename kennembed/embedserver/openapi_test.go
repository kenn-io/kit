package embedserver

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"image"
	"image/png"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedlocal"
)

var updateOpenAPI = flag.Bool("update-openapi", false, "rewrite the kennembed HTTP contract")

// Infer the wire shapes from the handlers' types. Raw input and embedding
// fields each carry two encodings that Go's static types cannot distinguish.
func wireSchema(t *testing.T, value any) *jsonschema.Schema {
	t.Helper()
	type schema = jsonschema.Schema
	s, err := jsonschema.ForType(reflect.TypeOf(value), &jsonschema.ForOptions{
		TypeSchemas: map[reflect.Type]*schema{
			reflect.TypeFor[[]byte](): {Type: "string", Format: "byte"},
			reflect.TypeFor[json.RawMessage](): {OneOf: []*schema{
				{Type: "string"}, {Type: "array", Items: &schema{Type: "string"}, MinItems: new(1)},
			}},
			reflect.TypeFor[any](): {OneOf: []*schema{
				{Type: "string", Format: "byte"}, {Type: "array", Items: &schema{Type: "number"}},
			}},
		},
	})
	require.NoError(t, err)
	// The handlers require non-empty input lists and always return arrays.
	for _, name := range []string{"inputs", "boxes", "models", "data"} {
		if field := s.Properties[name]; field != nil {
			field.Type, field.Types = "array", nil
		}
	}
	if dims := s.Properties["dimensions"]; dims != nil {
		dims.Minimum = new(0.0)
	}
	if format := s.Properties["encoding_format"]; format != nil {
		format.Enum = []any{"", "float", "base64"}
	}
	switch value.(type) {
	case request:
		s.Required = []string{"input"}
	case kitRequest:
		// The shared decoder also serves OpenAI requests outside kennembed.
		delete(s.Properties, "input")
		delete(s.Properties, "input_type")
		s.Required = []string{"model", "inputs"}
		s.Properties["inputs"].MinItems = new(1)
		input := s.Properties["inputs"].Items
		input.Properties["role"].Enum = []any{"query", "document"}
		input.Required = []string{"role"}
		input.OneOf = []*schema{
			{Required: []string{"text"}, Not: &schema{AnyOf: []*schema{{Required: []string{"media_type"}}, {Required: []string{"data"}}}}},
			{Required: []string{"media_type", "data"}, Not: &schema{Required: []string{"text"}}},
		}
	case embedclient.FaceRequest:
		s.Properties["boxes"].MinItems = new(1)
		s.Properties["boxes"].MaxItems = new(embedclient.MaxFaceBoxes)
	case kitResponse:
		delete(s.Properties, "object")
	case pingResponse:
		s.Required = []string{"ok", "service", "version", "pid", "pressure"}
	}
	return s
}

func TestKennembedOpenAPI(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	engine := &faceEngine{fakeEngine: &fakeEngine{dims: 2}, runFace: func(context.Context, image.Image, embedclient.FaceBox) ([]float32, error) {
		return []float32{1, 0}, nil
	}}
	_, record, done := startServe(t, ctx, t.TempDir(), engine, daemon.Endpoint.ListenContext)
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	var preview bytes.Buffer
	require.NoError(t, png.Encode(&preview, image.NewRGBA(image.Rect(0, 0, 8, 8))))
	face := embedclient.FaceRequest{Image: preview.Bytes(), Boxes: []embedclient.FaceBox{{Width: 1, Height: 1}}}
	faceJSON, err := json.Marshal(face)
	require.NoError(t, err)

	type object = map[string]any
	content := func(s *jsonschema.Schema) object {
		return object{"application/json": object{"schema": s}}
	}
	paths := object{}
	client := &http.Client{Timeout: 5 * time.Second}
	for _, tc := range []struct {
		path    string
		in, out any
		body    string
	}{
		{"/api/ping", nil, pingResponse{}, ""},
		{"/v1/models", nil, modelsResponse{}, ""},
		{"/v1/models/{id}", nil, pairResponse{}, ""},
		{"/v1/embed", kitRequest{}, kitResponse{}, `{"model":"nomic-embed-text","inputs":[{"role":"query","text":"hello"}]}`},
		{"/v1/embeddings", request{}, response{}, `{"input":"hello"}`},
		{"/v1/faces", face, embedclient.FaceResponse{}, string(faceJSON)},
	} {
		method := http.MethodGet
		out := wireSchema(t, tc.out)
		success := object{"description": "Success", "content": content(out)}
		responses := object{"200": success}
		op := object{"responses": responses}
		switch tc.in.(type) {
		case kitRequest, request:
			success["headers"] = object{embedclient.BatchItemsHeader: object{"schema": object{"type": "integer", "minimum": 1}}}
		}
		if tc.in != nil {
			method = http.MethodPost
			failure := object{"text/plain": object{"schema": object{"type": "string"}}}
			if _, ok := tc.in.(kitRequest); ok {
				failure = content(wireSchema(t, kitError{}))
				responses["409"] = object{"description": "The requested vector space no longer matches the configured pair", "content": failure}
				responses["424"] = object{"description": "Model unavailable", "content": failure}
			}
			responses["413"] = object{"description": "Request exceeds a size or work limit", "content": failure}
			responses["429"] = object{"description": "Server at capacity", "content": failure, "headers": object{
				"Retry-After": object{"schema": object{"type": "integer", "minimum": 1}},
				"Server":      object{"schema": object{"type": "string", "enum": []string{"kennembed"}}},
			}}
			responses["default"] = object{"description": "Request or inference error", "content": failure}
			in := wireSchema(t, tc.in)
			op["requestBody"] = object{"required": true, "content": content(in)}
			var body any
			require.NoError(t, json.Unmarshal([]byte(tc.body), &body))
			validateWire(t, in, body)
		}
		if tc.path == "/v1/models/{id}" {
			op["parameters"] = []object{{"in": "path", "name": "id", "required": true, "schema": object{"type": "string"}}}
			responses["404"] = object{"description": "Unknown model pair", "content": content(wireSchema(t, kitError{}))}
		}
		paths[tc.path] = object{strings.ToLower(method): op}
		req, err := http.NewRequestWithContext(ctx, method, record.Endpoint().BaseURL()+strings.Replace(tc.path, "{id}", nomicPair, 1), strings.NewReader(tc.body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		require.NoError(t, err)
		require.Contains(t, res.Header.Get("Content-Type"), "application/json", tc.path)
		var reply any
		err = json.NewDecoder(res.Body).Decode(&reply)
		require.NoError(t, res.Body.Close())
		require.Equal(t, http.StatusOK, res.StatusCode, tc.path)
		require.NoError(t, err, tc.path)
		validateWire(t, out, reply)
	}
	doc, err := json.MarshalIndent(object{
		"openapi": "3.1.0", "info": object{"title": "kennembed", "version": embedlocal.Version}, "paths": paths,
	}, "", "  ")
	require.NoError(t, err)
	doc = append(doc, '\n')
	const path = "../openapi.json"
	if *updateOpenAPI {
		require.NoError(t, os.WriteFile(path, doc, 0o644))
		return
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(want), string(doc), "HTTP contract changed: run make openapi and review the diff")
}

func validateWire(t *testing.T, s *jsonschema.Schema, body any) {
	t.Helper()
	resolved, err := s.Resolve(nil)
	require.NoError(t, err)
	require.NoError(t, resolved.Validate(body))
}
