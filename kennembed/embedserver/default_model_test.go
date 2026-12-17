package embedserver

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/internal/embedgpu"
)

func TestNewLocalModelEncodesWithSelectedDefault(t *testing.T) {
	library := filepath.Join(t.TempDir(), "runtime")
	require.NoError(t, os.WriteFile(library, nil, 0o600))
	local, err := NewLocalModel(t.Context(), t.TempDir(), library, embedlocal.Granite30MModel)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, local.Close()) })

	m := local.h.engine.(*models)
	var loaded string
	m.openText = func(_ context.Context, _, _, name string) (*model, error) {
		loaded = name
		return newModel(&closeCounter{dims: 384}), nil
	}
	vectors, err := local.Encode(t.Context(), 0, []embedclient.Input{{Role: embedconfig.RoleQuery, Text: "x"}})
	require.NoError(t, err)
	require.Len(t, vectors, 1)
	assert.Len(t, vectors[0], 384)
	assert.Equal(t, embedlocal.Granite30MModel, loaded)
}

// A configured default applies only to requests that name no model. The
// nomic-embed-text names keep meaning nomic.
func TestDefaultModelAppliesOnlyToEmptyName(t *testing.T) {
	library := filepath.Join(t.TempDir(), "runtime")
	require.NoError(t, os.WriteFile(library, nil, 0o600))
	custom := filepath.Join(t.TempDir(), "custom.gguf")
	require.NoError(t, os.WriteFile(custom, []byte("GGUF"), 0o600))
	m, err := openModelsWithProbe(t.Context(), t.TempDir(), library, custom, embedgpu.Report{}, io.Discard)
	require.NoError(t, err)
	// The two models return vectors of different widths, so each result
	// shows which model served it.
	m.openText = func(_ context.Context, _, _, name string) (*model, error) {
		if name == custom {
			return newModel(&closeCounter{dims: 4, cpu: true}), nil
		}
		return newModel(&closeCounter{dims: 8}), nil
	}
	local := newLocal(m)
	t.Cleanup(func() { assert.NoError(t, local.Close()) })

	for _, tc := range []struct {
		body, model, hint string
		width             int
	}{
		{`{"input":"x"}`, custom, "1", 4},
		{`{"model":"","input":"x"}`, custom, "1", 4},
		{`{"model":"nomic-embed-text","input":"x"}`, "nomic-embed-text", "", 8},
	} {
		recorder := httptest.NewRecorder()
		local.h.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/embeddings", strings.NewReader(tc.body)))
		require.Equal(t, http.StatusOK, recorder.Code, tc.body+" "+recorder.Body.String())
		var resp struct {
			Model string `json:"model"`
			Data  []struct {
				Embedding []float32 `json:"embedding"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &resp))
		assert.Equal(t, tc.model, resp.Model, tc.body)
		assert.Equal(t, tc.hint, recorder.Header().Get(embedclient.BatchItemsHeader), tc.body)
		require.Len(t, resp.Data, 1)
		assert.Len(t, resp.Data[0].Embedding, tc.width, tc.body)
	}
	vectors, err := local.Encode(t.Context(), 0, []embedclient.Input{{Role: embedconfig.RoleQuery, Text: "x"}})
	require.NoError(t, err)
	require.Len(t, vectors, 1)
	assert.Len(t, vectors[0], 4, "Local.Encode uses the default")

	// Handler serves the Local default behind the public model name.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/embed",
		strings.NewReader(`{"model":"example","inputs":[{"role":"query","text":"x"}]}`))
	rec := httptest.NewRecorder()
	Handler(local, []string{"example"}).ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "1", rec.Header().Get(embedclient.BatchItemsHeader))

	models := httptest.NewRecorder()
	local.h.availableModels(models, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil))
	var listed struct {
		Default string `json:"default"`
	}
	require.NoError(t, json.Unmarshal(models.Body.Bytes(), &listed))
	assert.Equal(t, custom, listed.Default)
}

func TestDefaultModelRejectsInvalidName(t *testing.T) {
	library := filepath.Join(t.TempDir(), "runtime")
	require.NoError(t, os.WriteFile(library, nil, 0o600))
	for _, name := range []string{"bare-unknown-name", `\\server\share\m.gguf`} {
		_, err := openModelsWithProbe(t.Context(), t.TempDir(), library, name, embedgpu.Report{}, io.Discard)
		require.ErrorContains(t, err, "default model", name)
	}
}
