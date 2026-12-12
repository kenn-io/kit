package embedserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedgpu"
)

func writeFakeGGUF(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	data := append([]byte{'G', 'G', 'U', 'F', 3, 0, 0, 0}, make([]byte, 32)...)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func TestResolveTextModelPathAliasesAndOverrides(t *testing.T) {
	gguf := filepath.Join(t.TempDir(), "cached.gguf")
	writeFakeGGUF(t, gguf)

	t.Run("default aliases map to nomic HF reference", func(t *testing.T) {
		for _, alias := range []string{"", "nomic-embed-text", "nomic-embed-text:latest", "nomic-embed-text:v1.5"} {
			var gotRef string
			got, err := resolveTextModelPath(t.Context(), "/unused/lib.so", "", alias, false, func(_ context.Context, ref string, offline bool) (string, error) {
				gotRef = ref
				if offline {
					return gguf, nil
				}
				return "", errors.New("unexpected online call")
			})
			require.NoError(t, err, alias)
			assert.Equal(t, embedassets.DefaultTextHFRef, gotRef, alias)
			assert.Equal(t, gguf, got)
		}
	})

	t.Run("default override redirects aliases to local file without invoking shim", func(t *testing.T) {
		localGGUF := filepath.Join(t.TempDir(), "custom-model.gguf")
		writeFakeGGUF(t, localGGUF)
		called := false
		got, err := resolveTextModelPath(t.Context(), "/unused/lib.so", localGGUF, "nomic-embed-text:latest", true, func(context.Context, string, bool) (string, error) {
			called = true
			return "", errors.New("shim must not be called")
		})
		require.NoError(t, err)
		assert.False(t, called)
		assert.Equal(t, localGGUF, got)
	})

	t.Run("explicit HF ref ignores default override", func(t *testing.T) {
		var gotRef string
		got, err := resolveTextModelPath(t.Context(), "/unused/lib.so", "/some/override.gguf", "Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0", false, func(_ context.Context, ref string, _ bool) (string, error) {
			gotRef = ref
			return gguf, nil
		})
		require.NoError(t, err)
		assert.Equal(t, "Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0", gotRef)
		assert.Equal(t, gguf, got)
	})
}

func TestResolveTextModelPathLocalBypass(t *testing.T) {
	failShim := func(context.Context, string, bool) (string, error) {
		require.Fail(t, "HF shim must be bypassed for local files")
		return "", errors.New("shim called")
	}

	t.Run("accepts .gguf file", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "model.gguf")
		writeFakeGGUF(t, p)
		got, err := resolveTextModelPath(t.Context(), "/unused/lib.so", "", p, true, failShim)
		require.NoError(t, err)
		assert.Equal(t, p, got)
	})

	t.Run("accepts extensionless GGUF blob such as Ollama blob path", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "blobs", "sha256-deadbeef")
		writeFakeGGUF(t, p)
		got, err := resolveTextModelPath(t.Context(), "/unused/lib.so", "", p, true, failShim)
		require.NoError(t, err)
		assert.Equal(t, p, got)
	})

	t.Run("accepts split GGUF path", func(t *testing.T) {
		dir := t.TempDir()
		p1 := filepath.Join(dir, "big-00001-of-00002.gguf")
		p2 := filepath.Join(dir, "big-00002-of-00002.gguf")
		writeFakeGGUF(t, p1)
		writeFakeGGUF(t, p2)
		got, err := resolveTextModelPath(t.Context(), "/unused/lib.so", "", p1, true, failShim)
		require.NoError(t, err)
		assert.Equal(t, p1, got)
	})

	t.Run("rejects non-GGUF local file", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "not-a-model.bin")
		require.NoError(t, os.WriteFile(p, []byte("plain text not gguf"), 0o600))
		_, err := resolveTextModelPath(t.Context(), "/unused/lib.so", "", p, true, failShim)
		require.ErrorContains(t, err, "not a GGUF file")
	})

	t.Run("resolves ollama: ref from OLLAMA_MODELS without shim", func(t *testing.T) {
		store := t.TempDir()
		t.Setenv("OLLAMA_MODELS", store)
		blobBytes := append([]byte{'G', 'G', 'U', 'F', 3, 0, 0, 0}, make([]byte, 32)...)
		sum := sha256.Sum256(blobBytes)
		digest := "sha256:" + hex.EncodeToString(sum[:])
		blobPath := filepath.Join(store, "blobs", "sha256-"+hex.EncodeToString(sum[:]))
		require.NoError(t, os.MkdirAll(filepath.Dir(blobPath), 0o700))
		require.NoError(t, os.WriteFile(blobPath, blobBytes, 0o600))

		manifestPath := filepath.Join(store, "manifests", "registry.ollama.ai", "library", "demo", "latest")
		require.NoError(t, os.MkdirAll(filepath.Dir(manifestPath), 0o700))
		manifest := `{"schemaVersion":2,"layers":[{"mediaType":"application/vnd.ollama.image.model","digest":"` + digest + `","size":40}]}`
		require.NoError(t, os.WriteFile(manifestPath, []byte(manifest), 0o600))

		got, err := resolveTextModelPath(t.Context(), "/unused/lib.so", "", "ollama:demo", true, failShim)
		require.NoError(t, err)
		assert.Equal(t, blobPath, got)
	})
}

func TestResolveTextModelPathOfflineAndErrorPropagation(t *testing.T) {
	gguf := filepath.Join(t.TempDir(), "downloaded.gguf")
	writeFakeGGUF(t, gguf)

	t.Run("offline mode does not attempt online download", func(t *testing.T) {
		var calls []bool
		_, err := resolveTextModelPath(t.Context(), "/unused/lib.so", "", "org/repo:Q8_0", true, func(_ context.Context, _ string, offline bool) (string, error) {
			calls = append(calls, offline)
			return "", errors.New("model not found in cache (offline)")
		})
		require.ErrorContains(t, err, "not found in cache")
		assert.Equal(t, []bool{true}, calls)
	})

	t.Run("online mode tries offline cache first, then downloads on miss", func(t *testing.T) {
		var calls []bool
		got, err := resolveTextModelPath(t.Context(), "/unused/lib.so", "", "org/repo:Q8_0", false, func(_ context.Context, _ string, offline bool) (string, error) {
			calls = append(calls, offline)
			if offline {
				return "", errors.New("cache miss")
			}
			return gguf, nil
		})
		require.NoError(t, err)
		assert.Equal(t, gguf, got)
		assert.Equal(t, []bool{true, false}, calls)
	})

	t.Run("propagates download error", func(t *testing.T) {
		_, err := resolveTextModelPath(t.Context(), "/unused/lib.so", "", "org/repo:Q8_0", false, func(_ context.Context, _ string, _ bool) (string, error) {
			return "", errors.New("404 repository not found")
		})
		require.ErrorContains(t, err, "404 repository not found")
	})

	t.Run("rejects invalid model reference", func(t *testing.T) {
		_, err := resolveTextModelPath(t.Context(), "/unused/lib.so", "", "bare-unknown-name", false, nil)
		require.ErrorContains(t, err, "invalid model reference")
	})
}

func TestHandlerDynamicDimensionsAndNotEmbeddingError(t *testing.T) {
	t.Run("non-768 model defaults to n_embd, truncates and renormalizes, rejects > n_embd", func(t *testing.T) {
		const modelDims = 1024
		e := &fakeEngine{
			dims: modelDims,
			run: func(_ context.Context, _ string) ([]float32, int, error) {
				v := make([]float32, modelDims)
				v[0], v[1], v[1023] = 3, 4, 12
				return v, 5, nil
			},
		}
		h := &handler{engine: e, gate: make(chan struct{}, 1)}

		// Default dimensions returns full 1024-dim unit vector.
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0","input":"hello"}`)))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var full struct {
			Data []struct {
				Embedding []float32 `json:"embedding"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &full))
		require.Len(t, full.Data[0].Embedding, modelDims)
		// Norm of (3, 4, 12) is 13.
		assert.InDelta(t, 3.0/13.0, full.Data[0].Embedding[0], 1e-6)

		// Requested dimensions=2 truncates to (3, 4) and re-normalizes to (0.6, 0.8).
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0","input":"hello","dimensions":2}`)))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var trunc struct {
			Data []struct {
				Embedding []float32 `json:"embedding"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &trunc))
		require.Len(t, trunc.Data[0].Embedding, 2)
		assert.InDelta(t, 0.6, trunc.Data[0].Embedding[0], 1e-6)
		assert.InDelta(t, 0.8, trunc.Data[0].Embedding[1], 1e-6)
		norm := math.Hypot(float64(trunc.Data[0].Embedding[0]), float64(trunc.Data[0].Embedding[1]))
		assert.InDelta(t, 1.0, norm, 1e-6)

		// Requested dimensions > n_embd is rejected with HTTP 400.
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0","input":"hello","dimensions":1025}`)))
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), "between 0 and 1024")
	})

	t.Run("not an embedding model error returns HTTP 400", func(t *testing.T) {
		e := &fakeEngine{
			run: func(context.Context, string) ([]float32, int, error) {
				return nil, 0, errors.Join(errNotEmbeddingModel, errors.New("chat.gguf has pooling type NONE"))
			},
		}
		h := &handler{engine: e, gate: make(chan struct{}, 1)}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"org/chat:Q4_K_M","input":"hello"}`)))
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), "not an embedding model")
	})
}

func TestHFShimCachePathAllPlatforms(t *testing.T) {
	pathBytes := append([]byte("/fake/cache"), 0)
	errBytes := append([]byte("cache failed"), 0)
	var freed int
	shim := &hfShim{
		cacheDir: func(outPath **byte, _ **byte) int32 {
			*outPath = &pathBytes[0]
			return 0
		},
		free: func(*byte) { freed++ },
	}
	got, err := shim.cachePath()
	require.NoError(t, err)
	assert.Equal(t, "/fake/cache", got)
	assert.Equal(t, 1, freed)

	shim.cacheDir = func(_ **byte, outErr **byte) int32 {
		*outErr = &errBytes[0]
		return 1
	}
	_, err = shim.cachePath()
	require.EqualError(t, err, "cache failed")
	assert.Equal(t, 2, freed)
}

func TestHFShimResolveCancellationReturnsCtxErrEvenOnNativeSuccess(t *testing.T) {
	pathBytes := append([]byte("/fake/downloaded.gguf"), 0)
	var freed int
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	shim := &hfShim{
		resolve: func(_ string, _ int32, cancelFlag *int32, outPath **byte, _ **byte) int32 {
			cancel()
			// Wait for AfterFunc to observe cancellation and set cancelFlag.
			for atomic.LoadInt32(cancelFlag) == 0 {
				runtime.Gosched()
			}
			// Simulate native call racing to report success right as ctx canceled.
			*outPath = &pathBytes[0]
			return 0
		},
		free: func(*byte) { freed++ },
	}
	got, err := shim.resolveRef(ctx, "org/model:Q8_0", false)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, got)
	assert.Equal(t, 1, freed, "returned native string must still be freed after cancellation")
}

func TestOpenTextModelWithEnvNeverLoadsAfterCanceledResolve(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "libonnxruntime.so")
	require.NoError(t, os.WriteFile(lib, []byte("stub"), 0o600))
	gguf := filepath.Join(dir, "model.gguf")
	writeFakeGGUF(t, gguf)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	env := defaultEngineEnv(dir, lib, embedgpu.Report{}, io.Discard)
	env.modelName = "org/model:Q8_0"
	env.resolveHF = func(_ context.Context, _ string, _ bool) (string, error) {
		cancel()
		return gguf, nil
	}
	_, err := openTextModelWithEnv(ctx, env)
	require.ErrorIs(t, err, context.Canceled)
}
