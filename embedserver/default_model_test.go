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
	"go.kenn.io/kit/internal/embedgpu"
)

// A configured default applies only to requests that name no model. The
// nomic-embed-text names keep meaning nomic.
func TestDefaultModelAppliesOnlyToEmptyName(t *testing.T) {
	library := filepath.Join(t.TempDir(), "runtime")
	require.NoError(t, os.WriteFile(library, nil, 0o600))
	custom := filepath.Join(t.TempDir(), "custom.gguf")
	require.NoError(t, os.WriteFile(custom, []byte("GGUF"), 0o600))
	m, err := openModelsWithProbe(t.Context(), t.TempDir(), library, custom, embedgpu.Report{}, io.Discard)
	require.NoError(t, err)
	var loaded []string
	m.openText = func(_ context.Context, _, _, name string) (*model, error) {
		loaded = append(loaded, name)
		return newModel(&closeCounter{dims: 768}), nil
	}
	local := newLocal(m)
	t.Cleanup(func() { assert.NoError(t, local.Close()) })

	_, err = m.textModelFor(t.Context(), "")
	require.NoError(t, err)
	_, err = m.textModelFor(t.Context(), "nomic-embed-text")
	require.NoError(t, err)
	assert.Equal(t, []string{custom, "nomic-embed-text"}, loaded)

	for _, body := range []string{`{"input":"x"}`, `{"model":"","input":"x"}`} {
		recorder := httptest.NewRecorder()
		local.h.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/embeddings", strings.NewReader(body)))
		assert.Equal(t, http.StatusOK, recorder.Code, body+" "+recorder.Body.String())
	}
	vectors, err := local.Encode(t.Context(), 0, []embedclient.Input{{Role: embedconfig.RoleQuery, Text: "x"}})
	require.NoError(t, err)
	require.Len(t, vectors, 1)
	assert.Equal(t, []string{custom, "nomic-embed-text"}, loaded, "Local.Encode and requests without a model reuse the loaded default")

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
