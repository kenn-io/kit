package embedserver

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/internal/embedgpu"
)

type fakeTextRT struct {
	place string
}

func (f *fakeTextRT) infer(context.Context, []int) ([]float32, error) {
	v := make([]float32, 768)
	v[0] = 1
	return v, nil
}
func (f *fakeTextRT) placement() string              { return f.place }
func (f *fakeTextRT) tokenize(string) ([]int, error) { return []int{1}, nil }
func (f *fakeTextRT) dimensions() int                { return 768 }
func (f *fakeTextRT) isCPU() bool                    { return true }
func (f *fakeTextRT) Close() error                   { return nil }

type fakeGPUTextRT struct {
	place string
}

func (f *fakeGPUTextRT) infer(context.Context, []int) ([]float32, error) {
	v := make([]float32, 768)
	v[0] = 1
	return v, nil
}
func (f *fakeGPUTextRT) placement() string              { return f.place }
func (f *fakeGPUTextRT) tokenize(string) ([]int, error) { return []int{1}, nil }
func (f *fakeGPUTextRT) dimensions() int                { return 768 }
func (f *fakeGPUTextRT) isCPU() bool                    { return false }
func (f *fakeGPUTextRT) Close() error                   { return nil }

func (f *fakeGPUTextRT) inferBatch(_ context.Context, ids [][]int) ([][]float32, error) {
	out := make([][]float32, len(ids))
	for i := range ids {
		v := make([]float32, 768)
		v[0] = 1
		out[i] = v
	}
	return out, nil
}
func (f *fakeGPUTextRT) batchTokens() int { return 4096 }

// inputCounter records how many inputs each /embeddings request carries.
type inputCounter struct {
	mu    sync.Mutex
	sizes []int
}

func (c *inputCounter) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/embeddings") {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		var parsed struct {
			Input []any `json:"input"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.sizes = append(c.sizes, len(parsed.Input))
		c.mu.Unlock()
	}
	return http.DefaultTransport.RoundTrip(req)
}

func startServeWithModels(t *testing.T, ctx context.Context, m *models, onCPUText func()) (daemon.RuntimeRecord, <-chan error) {
	t.Helper()
	dir := t.TempDir()
	done := make(chan error, 1)
	go func() {
		done <- serve(
			ctx,
			Options{DataDir: dir, OnCPUText: onCPUText},
			func(context.Context, string, string) (engine, error) { return m, nil },
			daemon.Endpoint.ListenContext,
		)
	}()
	store := daemon.RuntimeStore{Dir: dir, Prefix: "kit-embed"}
	var record daemon.RuntimeRecord
	require.Eventually(t, func() bool {
		found, _, ok, err := daemon.Discover(t.Context(), store, daemon.DiscoverOptions{})
		if err != nil || !ok {
			return false
		}
		record = found
		return true
	}, 5*time.Second, 10*time.Millisecond)
	return record, done
}

// Lowering OS priority and sending Kit-Batch-Items: 1 depend on whether the
// loaded text engine runs on the CPU or on a GPU.
func TestServeEngineDependentHintAndPriority(t *testing.T) {
	for _, tc := range []struct {
		name           string
		cpu            bool
		wantHeader     string
		wantLowerCalls int32
		inputs         []string
		wantBatchSizes []int
	}{
		{
			name:           "cpu text lowers priority and sends hint 1",
			cpu:            true,
			wantHeader:     "1",
			wantLowerCalls: 1,
			inputs:         []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"},
			wantBatchSizes: []int{8, 1, 1},
		},
		{
			name:           "gpu text keeps normal priority and sends no hint",
			cpu:            false,
			wantHeader:     "",
			wantLowerCalls: 0,
			inputs:         []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n", "o", "p"},
			wantBatchSizes: []int{8, 8},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lib := filepath.Join(t.TempDir(), "runtime")
			require.NoError(t, os.WriteFile(lib, nil, 0o600))
			m, err := openModelsWithProbe(t.Context(), t.TempDir(), lib, "", embedgpu.Report{}, io.Discard)
			require.NoError(t, err)
			m.openText = func(context.Context, string, string, string) (*model, error) {
				if tc.cpu {
					return newModel(&fakeTextRT{place: "CPU (llama.cpp)"}), nil
				}
				return newModel(&fakeGPUTextRT{place: "GPU test"}), nil
			}

			var lowered atomic.Int32
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			record, done := startServeWithModels(t, ctx, m, func() { lowered.Add(1) })
			defer func() {
				cancel()
				require.NoError(t, <-done)
			}()

			// Priority must not be lowered at startup before the text model loads.
			assert.Equal(t, int32(0), lowered.Load(), "startup must not lower priority before text engine selection")

			base := record.Endpoint().BaseURL() + "/v1"
			for _, route := range []struct{ path, body string }{
				{"/embed", `{"model":"nomic-embed-text","dimensions":8,"inputs":[{"role":"document","text":"a"}]}`},
				{"/embeddings", `{"model":"nomic-embed-text","input":["a"]}`},
			} {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+route.path, strings.NewReader(route.body))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				res, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				res.Body.Close()
				assert.Equal(t, http.StatusOK, res.StatusCode, route.path)
				assert.Equal(t, tc.wantHeader, res.Header.Get(embedclient.BatchItemsHeader), route.path)
			}
			assert.Equal(t, tc.wantLowerCalls, lowered.Load())

			// Fresh client exercises first-request batch size and learned hint behavior.
			counter := new(inputCounter)
			client, err := embedclient.New(embedclient.Options{
				Model:      embedconfig.Model{Name: "nomic-embed-text", Dimensions: 768, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone},
				Deployment: embedconfig.Deployment{BaseURL: base},
				Batch:      embedconfig.Batch{Items: 8},
				HTTP:       &http.Client{Transport: counter},
			})
			require.NoError(t, err)
			_, err = client.EmbedTexts(t.Context(), embedconfig.RoleDocument, tc.inputs)
			require.NoError(t, err)
			assert.Equal(t, tc.wantBatchSizes, counter.sizes)
			assert.Equal(t, tc.wantLowerCalls, lowered.Load(), "OnCPUText must run at most once")
		})
	}
}

// countingCPURT records how many CPU inferences run at once. Each inference
// waits for release, so overlapping inferences stay visible to the test.
type countingCPURT struct {
	fakeTextRT
	active, peak *atomic.Int32
	release      chan struct{}
}

func (c *countingCPURT) infer(ctx context.Context, ids []int) ([]float32, error) {
	n := c.active.Add(1)
	defer c.active.Add(-1)
	for {
		p := c.peak.Load()
		if n <= p || c.peak.CompareAndSwap(p, n) {
			break
		}
	}
	<-c.release
	return c.fakeTextRT.infer(ctx, ids)
}

// The cpu-cores budget covers the whole process, so two models on the CPU
// must not run inference at the same time.
func TestCPUTextModelsShareOneSlot(t *testing.T) {
	lib := filepath.Join(t.TempDir(), "runtime")
	require.NoError(t, os.WriteFile(lib, nil, 0o600))
	m, err := openModelsWithProbe(t.Context(), t.TempDir(), lib, "", embedgpu.Report{}, io.Discard)
	require.NoError(t, err)
	defer func() { require.NoError(t, m.Close()) }()
	var active, peak atomic.Int32
	release := make(chan struct{})
	// Deferred calls run last-first: free blocked inferences before Close
	// waits for them, even when an assertion stops the test early.
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	m.openText = func(context.Context, string, string, string) (*model, error) {
		return newModel(&countingCPURT{place: "CPU (llama.cpp)", active: &active, peak: &peak, release: release}), nil
	}
	var wg sync.WaitGroup
	for _, name := range []string{"acme/a-GGUF:Q8_0", "acme/b-GGUF:Q8_0"} {
		wg.Go(func() {
			_, _, _, err := m.embedAllFor(t.Context(), name, 0, []string{"a"})
			assert.NoError(t, err)
		})
	}
	require.Eventually(t, func() bool { return active.Load() >= 1 }, 5*time.Second, time.Millisecond)
	assert.Never(t, func() bool { return peak.Load() > 1 }, 100*time.Millisecond, time.Millisecond,
		"CPU text models must share one inference slot")
	unblock()
	wg.Wait()
}

// A model that falls back to the CPU must not shrink batches for a GPU model
// served by the same process.
func TestServeBatchHintFollowsRequestedModel(t *testing.T) {
	const gpuModel = "acme/gpu-embed-GGUF:Q8_0"
	lib := filepath.Join(t.TempDir(), "runtime")
	require.NoError(t, os.WriteFile(lib, nil, 0o600))
	m, err := openModelsWithProbe(t.Context(), t.TempDir(), lib, gpuModel, embedgpu.Report{}, io.Discard)
	require.NoError(t, err)
	m.openText = func(_ context.Context, _, _, name string) (*model, error) {
		if name == gpuModel {
			return newModel(&fakeGPUTextRT{place: "GPU test"}), nil
		}
		return newModel(&fakeTextRT{place: "CPU (llama.cpp)"}), nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	record, done := startServeWithModels(t, ctx, m, func() {})
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := record.Endpoint().BaseURL() + "/v1"
	post := func(path, body string) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode, path)
		return resp.Header.Get(embedclient.BatchItemsHeader)
	}
	// Load nomic on CPU before requesting the GPU default.
	assert.Equal(t, "1", post("/embeddings", `{"model":"nomic-embed-text","input":["a"]}`))
	for _, route := range []struct{ path, body string }{
		{"/embeddings", `{"input":["a"]}`},
		{"/embeddings", `{"model":"` + gpuModel + `","input":["a"]}`},
		{"/embed", `{"model":"` + gpuModel + `","dimensions":8,"inputs":[{"role":"document","text":"a"}]}`},
	} {
		assert.Empty(t, post(route.path, route.body), "GPU model on %s must not get the CPU model's hint", route.path)
	}
	assert.Equal(t, "1", post("/embed", `{"model":"nomic-embed-text","dimensions":8,"inputs":[{"role":"document","text":"a"}]}`))
}

// Faces never trigger OnCPUText or advertise Kit-Batch-Items, even when text
// runs on the CPU or has not loaded yet.
func TestServeFacesNeverSendBatchHintOrLowerPriority(t *testing.T) {
	var lowered atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := &faceEngine{
		fakeEngine: new(fakeEngine),
		runFace: func(context.Context, image.Image, embedclient.FaceBox) ([]float32, error) {
			return make([]float32, 512), nil
		},
	}
	dir := t.TempDir()
	done := make(chan error, 1)
	go func() {
		done <- serve(
			ctx,
			Options{DataDir: dir, OnCPUText: func() { lowered.Add(1) }},
			func(context.Context, string, string) (engine, error) { return e, nil },
			daemon.Endpoint.ListenContext,
		)
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	store := daemon.RuntimeStore{Dir: dir, Prefix: "kit-embed"}
	var record daemon.RuntimeRecord
	require.Eventually(t, func() bool {
		found, _, ok, err := daemon.Discover(t.Context(), store, daemon.DiscoverOptions{})
		if err != nil || !ok {
			return false
		}
		record = found
		return true
	}, 5*time.Second, 10*time.Millisecond)

	var preview bytes.Buffer
	require.NoError(t, png.Encode(&preview, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	body, err := json.Marshal(embedclient.FaceRequest{Image: preview.Bytes(), Boxes: []embedclient.FaceBox{{Width: 1, Height: 1}}})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, record.Endpoint().BaseURL()+"/v1/faces", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	res.Body.Close()
	assert.Equal(t, http.StatusOK, res.StatusCode)
	assert.Empty(t, res.Header.Get(embedclient.BatchItemsHeader))
	assert.Equal(t, int32(0), lowered.Load())
}
