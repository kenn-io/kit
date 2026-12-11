package embedserver

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedgpu"
	"go.kenn.io/kit/internal/embedtest"
)

// TestNativeParity uses public, synthetic Ollama outputs. Ordinary unit tests
// need no native runtime or network. CI sets both paths and runs this test on
// Linux, macOS, and Windows with cached, checksummed assets.
func TestNativeParity(t *testing.T) {
	dir, library := os.Getenv("KIT_EMBED_TEST_DIR"), os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if dir == "" || library == "" {
		t.Skip("set KIT_EMBED_TEST_DIR and KIT_EMBED_TEST_LIBRARY for native parity")
	}
	for _, order := range [][]string{{embedassets.TextModel, embedassets.ArcticXSModel}, {embedassets.ArcticXSModel, embedassets.TextModel}} {
		e, err := loadModels(t.Context(), dir, library)
		require.NoError(t, err)
		m, ok := e.(*models)
		require.True(t, ok)
		ctx, cancel := context.WithCancel(t.Context())
		record, done := startServeWithModels(t, ctx, m, nil)
		stopped := false
		t.Cleanup(func() {
			cancel()
			if !stopped {
				<-done
			}
		})
		for _, name := range order {
			fixture := "testdata/ollama.json"
			if name == embedassets.ArcticXSModel {
				fixture = "testdata/arctic-xs.json"
			}
			for _, sample := range embedtest.Load(t, fixture) {
				for _, route := range []string{"/v1/embeddings", "/v1/embed"} {
					var body []byte
					if route == "/v1/embed" {
						body, err = json.Marshal(map[string]any{"model": name, "inputs": []map[string]string{{"role": "document", "text": sample.Input}}})
					} else {
						body, err = json.Marshal(map[string]string{"model": name, "input": sample.Input})
					}
					require.NoError(t, err)
					req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, record.Endpoint().BaseURL()+route, strings.NewReader(string(body)))
					require.NoError(t, err)
					response, err := http.DefaultClient.Do(req)
					require.NoError(t, err)
					var result struct {
						Data []struct {
							Embedding []float32 `json:"embedding"`
						} `json:"data"`
						Usage struct {
							Prompt int `json:"prompt_tokens"`
						} `json:"usage"`
					}
					require.Equal(t, http.StatusOK, response.StatusCode)
					require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
					require.NoError(t, response.Body.Close())
					require.Len(t, result.Data, 1)
					if route == "/v1/embeddings" {
						assert.Equal(t, sample.Tokens, result.Usage.Prompt, sample.Input)
					}
					sample.AssertParity(t, result.Data[0].Embedding)
				}
			}
		}
		cancel()
		err = <-done
		stopped = true
		require.NoError(t, err)
	}
}

func BenchmarkNativeText(b *testing.B) {
	dir, library := os.Getenv("KIT_EMBED_TEST_DIR"), os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if dir == "" || library == "" {
		b.Skip("native model assets are unset")
	}
	for _, name := range []string{embedassets.TextModel, embedassets.ArcticXSModel} {
		b.Run(name, func(b *testing.B) {
			spec, _ := embedassets.LookupModel(name)
			spec.Engines = []string{"cpu"}
			env := defaultEngineEnv(dir, library, embedgpu.Report{}, os.Stderr)
			m, err := openTextModelWithEnv(b.Context(), env, spec)
			require.NoError(b, err)
			defer func() { require.NoError(b, m.Close()) }()
			text := strings.Repeat("The agent inspected the repository and updated the implementation. ", 12)
			b.ResetTimer()
			for b.Loop() {
				_, _, err = m.embed(b.Context(), text)
				require.NoError(b, err)
			}
		})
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
