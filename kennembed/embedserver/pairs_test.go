package embedserver

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedassets"
)

func TestResolveBuiltinVision(t *testing.T) {
	t.Setenv("LLAMA_ARG_OFFLINE", "")
	dir := t.TempDir()
	data := []byte("vision")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write(data)
	}))
	defer server.Close()
	asset := embedassets.Asset{
		Name: "model.onnx", URL: server.URL, Size: int64(len(data)), Digest: fmt.Sprintf("%x", sha256.Sum256(data)),
	}

	_, err := resolveBuiltinVision(t.Context(), dir, asset, true)
	require.ErrorIs(t, err, os.ErrNotExist)
	path, err := resolveBuiltinVision(t.Context(), dir, asset, false)
	require.NoError(t, err)
	require.Equal(t, int32(1), requests.Load())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = resolveBuiltinVision(ctx, dir, asset, false)
	require.ErrorIs(t, err, context.Canceled)
	_, err = resolveBuiltinVision(t.Context(), dir, asset, false)
	require.NoError(t, err)
	require.Equal(t, int32(1), requests.Load())

	require.NoError(t, os.WriteFile(path, []byte("broken"), 0o600))
	t.Setenv("LLAMA_ARG_OFFLINE", "1")
	_, err = resolveBuiltinVision(t.Context(), dir, asset, false)
	require.ErrorContains(t, err, "SHA-256")
	require.Equal(t, int32(1), requests.Load())
	t.Setenv("LLAMA_ARG_OFFLINE", "")
	_, err = resolveBuiltinVision(t.Context(), dir, asset, false)
	require.NoError(t, err)
	require.Equal(t, int32(2), requests.Load())
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, data, got)
}
