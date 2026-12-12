package embedserver

import (
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedtest"
)

// stagedNomicResolver serves the nomic GGUF that CI stages in dir for the
// built-in default model, so native tests load it without network access.
// It returns nil when nothing is staged, and resolution then uses llama.cpp's
// Hugging Face cache.
func stagedNomicResolver(dir string) hfResolver {
	staged := nativeTextModelPath(dir)
	if _, err := os.Stat(staged); err != nil {
		return nil
	}
	return func(_ context.Context, ref string, _ bool) (string, error) {
		if ref != embedassets.DefaultTextHFRef {
			return "", fmt.Errorf("native tests stage only %s, not %s", embedassets.DefaultTextHFRef, ref)
		}
		return staged, nil
	}
}

func nativeTextModelPath(dir string) string {
	return filepath.Join(dir, "nomic-embed-text-v1.5.f16.gguf")
}

// loadNativeModel opens the default text model the way the server does.
func loadNativeModel(ctx context.Context, dir, library string) (engine, error) {
	probe, err := probeHostGPU(ctx, library)
	if err != nil {
		return nil, err
	}
	env := defaultEngineEnv(dir, library, probe, io.Discard)
	env.resolveHF = stagedNomicResolver(dir)
	return openTextModelWithEnv(ctx, env)
}

// newNativeLocal is NewLocal with the staged nomic GGUF.
func newNativeLocal(t *testing.T, dir, library string) *Local {
	t.Helper()
	m, err := openModelsContext(t.Context(), dir, library, "", io.Discard)
	require.NoError(t, err)
	m.env.resolveHF = stagedNomicResolver(dir)
	return newLocal(m)
}

// TestNativeParity uses public, synthetic Ollama outputs. Ordinary unit tests
// need no native runtime or network. CI sets both paths and runs this test on
// Linux, macOS, and Windows with cached, checksummed assets.
func TestNativeParity(t *testing.T) {
	dir, library := os.Getenv("KIT_EMBED_TEST_DIR"), os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if dir == "" || library == "" {
		t.Skip("set KIT_EMBED_TEST_DIR and KIT_EMBED_TEST_LIBRARY for native parity")
	}
	samples := embedtest.Load(t, "testdata/ollama.json")
	e, err := loadNativeModel(t.Context(), dir, library)
	require.NoError(t, err)
	defer func() { require.NoError(t, e.Close()) }()
	for _, sample := range samples {
		actual, tokens, err := e.embed(t.Context(), sample.Input)
		require.NoError(t, err)
		assert.Equal(t, sample.Tokens, tokens, sample.Input)
		sample.AssertParity(t, actual)
	}
}

// pauseAfterFirstFace runs the first face through the real engine, then waits
// for that request's context to end, so a test can cancel a request partway
// through real inference.
type pauseAfterFirstFace struct {
	engine
	ran     chan struct{}
	handled chan struct{}
	once    sync.Once
}

func (p *pauseAfterFirstFace) embedFace(ctx context.Context, preview image.Image, box embedclient.FaceBox) ([]float32, error) {
	faces, ok := p.engine.(interface {
		embedFace(context.Context, image.Image, embedclient.FaceBox) ([]float32, error)
	})
	if !ok {
		return nil, errors.New("face models unavailable")
	}
	vector, err := faces.embedFace(ctx, preview, box)
	p.once.Do(func() {
		close(p.ran)
		<-ctx.Done()
	})
	return vector, err
}

func TestNativeFaces(t *testing.T) {
	dir, library := os.Getenv("KIT_EMBED_TEST_DIR"), os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if dir == "" || library == "" {
		t.Skip("native face fixture is unset")
	}
	e, err := loadModels(t.Context(), dir, library)
	require.NoError(t, err)
	defer func() { require.NoError(t, e.Close()) }()
	h := &handler{engine: e, gate: make(chan struct{}, 1), previews: make(chan struct{}, 1), log: os.Stderr}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/faces", h.faces)
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := embedclient.New(embedclient.Options{Model: embedconfig.Model{Name: "nomic-embed-text", Dimensions: 768, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone}, Deployment: embedconfig.Deployment{BaseURL: server.URL + "/v1"}})
	require.NoError(t, err)
	embedtest.AssertFaces(t, client, dir, filepath.Join("testdata", "faces", "boxes.json"))
	t.Run("canceled request leaves face engine healthy", func(t *testing.T) {
		photo, err := os.ReadFile(filepath.Join(dir, "faces", "commons-glenn-official.jpg"))
		require.NoError(t, err)
		box := []embedclient.FaceBox{{X: .12, Y: .01, Width: .57, Height: .61}}
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = client.EmbedFaces(canceledCtx, photo, box)
		require.ErrorIs(t, err, context.Canceled)
		result, err := client.EmbedFaces(t.Context(), photo, box)
		require.NoError(t, err)
		require.Len(t, result.Data, 1)
		require.Len(t, result.Data[0].Embedding, 512)
	})
	t.Run("request canceled during inference leaves face engine healthy", func(t *testing.T) {
		photo, err := os.ReadFile(filepath.Join(dir, "faces", "commons-glenn-official.jpg"))
		require.NoError(t, err)
		box := embedclient.FaceBox{X: .12, Y: .01, Width: .57, Height: .61}
		baseline, err := client.EmbedFaces(t.Context(), photo, []embedclient.FaceBox{box})
		require.NoError(t, err)

		paused := &pauseAfterFirstFace{engine: e, ran: make(chan struct{}), handled: make(chan struct{})}
		ph := &handler{engine: paused, gate: make(chan struct{}, 1), previews: make(chan struct{}, 1), log: os.Stderr}
		pmux := http.NewServeMux()
		pmux.HandleFunc("/v1/faces", func(w http.ResponseWriter, r *http.Request) {
			defer close(paused.handled)
			ph.faces(w, r)
		})
		pserver := httptest.NewServer(pmux)
		defer pserver.Close()
		pclient, err := embedclient.New(embedclient.Options{Model: embedconfig.Model{Name: "nomic-embed-text", Dimensions: 768, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone}, Deployment: embedconfig.Deployment{BaseURL: pserver.URL + "/v1"}})
		require.NoError(t, err)

		// The first box runs through the real face models. The request is
		// canceled while the server is still handling it, before the second box.
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		canceled := make(chan error, 1)
		go func() {
			_, err := pclient.EmbedFaces(ctx, photo, []embedclient.FaceBox{box, box})
			canceled <- err
		}()
		<-paused.ran
		cancel()
		require.ErrorIs(t, <-canceled, context.Canceled)
		<-paused.handled

		result, err := client.EmbedFaces(t.Context(), photo, []embedclient.FaceBox{box})
		require.NoError(t, err)
		require.Len(t, result.Data, 1)
		assert.InDeltaSlice(t, baseline.Data[0].Embedding, result.Data[0].Embedding, 1e-5)
	})
	t.Run("128 boxes with default transport", func(t *testing.T) {
		photo, err := os.ReadFile(filepath.Join(dir, "faces", "commons-glenn-official.jpg"))
		require.NoError(t, err)
		boxes := make([]embedclient.FaceBox, 128)
		for i := range boxes {
			boxes[i] = embedclient.FaceBox{X: .12, Y: .01, Width: .57, Height: .61}
		}
		result, err := client.EmbedFaces(t.Context(), photo, boxes)
		require.NoError(t, err)
		require.Len(t, result.Data, 128)
		for i, item := range result.Data {
			assert.Equal(t, i, item.Index)
			require.Len(t, item.Embedding, 512)
		}
	})
}
