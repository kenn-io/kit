package embedlocal

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/internal/embedassets"
)

func TestEndpointPassesDefaultModelFlag(t *testing.T) {
	ollama := httptest.NewServer(http.NotFoundHandler())
	defer ollama.Close()
	dir := t.TempDir()
	executable, err := os.Executable()
	require.NoError(t, err)
	t.Cleanup(func() { waitForChildren(t, dir) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	local := filepath.Join(dir, "custom.gguf")
	_, err = endpoint(ctx, Options{DataDir: dir, Executable: executable, DefaultModel: local, SkipOllama: true}, ollama.URL, 0)
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(dir, "model.arg"))
	require.NoError(t, err)
	assert.Equal(t, local, string(got))
}

func TestEndpointRefusesServerWithOtherDefault(t *testing.T) {
	for _, tc := range []struct {
		name, want, running, model string
		refused                    bool
	}{
		{name: "same default", want: "org/a:Q8_0", running: "org/a:Q8_0"},
		{name: "alias matches nomic", want: "nomic-embed-text", running: embedassets.DefaultTextHFRef},
		{name: "other default", want: "org/a:Q8_0", running: "org/b:Q8_0", refused: true},
		{name: "arctic other default", model: ArcticXSModel, want: "org/a:Q8_0", running: "org/b:Q8_0", refused: true},
		{name: "arctic default", model: ArcticXSModel, want: ArcticXSModel, running: ArcticXSModel},
		{name: "unset accepts any", want: "", running: "org/b:Q8_0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ping := daemon.NewPingHandler(daemon.PingHandlerOptions{Service: Service, Version: Version})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/ping":
					ping.ServeHTTP(w, r)
				case "/v1/models":
					models := []string{TextModel}
					if tc.model == ArcticXSModel {
						models = append(models, ArcticXSModel)
					}
					assert.NoError(t, json.MarshalWrite(w, map[string]any{"models": models, "default": tc.running}))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			ep, err := daemon.ParseEndpoint(server.URL, daemon.ParseEndpointOptions{TCPPolicy: daemon.RequireLoopback})
			require.NoError(t, err)
			record := daemon.NewRuntimeRecord(Service, Version, ep)
			_, err = (daemon.RuntimeStore{Dir: dir, Prefix: Service}).Write(record)
			require.NoError(t, err)
			got, err := endpoint(t.Context(), Options{DataDir: dir, Model: tc.model, DefaultModel: tc.want, SkipOllama: true}, "", time.Second)
			if !tc.refused {
				require.NoError(t, err)
				assert.Equal(t, server.URL+"/v1", got)
				return
			}
			mismatch, ok := errors.AsType[*DefaultModelError](err)
			require.True(t, ok, "want DefaultModelError, got %v", err)
			assert.Equal(t, DefaultModelError{PID: record.PID, Running: tc.running, Want: tc.want}, *mismatch)
		})
	}
}

// Ollama serves only nomic, so a non-nomic default must not route there.
func TestEndpointSkipsOllamaForOtherDefault(t *testing.T) {
	var probes atomic.Int32
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		probes.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer ollama.Close()
	dir := t.TempDir()
	_, err := endpoint(t.Context(), Options{DataDir: dir, DefaultModel: "org/a:Q8_0"}, ollama.URL, time.Second)
	require.ErrorIs(t, err, ErrNotFound)
	assert.Zero(t, probes.Load())

	got, err := endpoint(t.Context(), Options{DataDir: dir, DefaultModel: "nomic-embed-text"}, ollama.URL, time.Second)
	require.NoError(t, err)
	assert.Equal(t, ollama.URL+"/v1", got)
}

func TestEndpointRejectsInvalidDefault(t *testing.T) {
	_, err := endpoint(t.Context(), Options{DataDir: t.TempDir(), DefaultModel: "bare-unknown-name", SkipOllama: true}, "", time.Second)
	require.ErrorContains(t, err, "DefaultModel")
}
