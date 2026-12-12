package embedserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedgpu"
)

type widthRuntime int

func (r widthRuntime) infer(context.Context, []int) ([]float32, error) {
	v := make([]float32, r)
	v[0] = 1
	return v, nil
}
func (widthRuntime) placement() string { return "test" }
func (widthRuntime) Close() error      { return nil }

type blockedRuntime struct{ started, release chan struct{} }

func (r blockedRuntime) infer(ctx context.Context, _ []int) ([]float32, error) {
	close(r.started)
	select {
	case <-r.release:
		return widthRuntime(384).infer(ctx, nil)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (blockedRuntime) placement() string { return "test" }
func (blockedRuntime) Close() error      { return nil }

type concurrentCPURuntime struct {
	started chan struct{}
	release chan struct{}
	running atomic.Int32
	peak    atomic.Int32
}

func (r *concurrentCPURuntime) infer(context.Context, []int) ([]float32, error) {
	n := r.running.Add(1)
	for old := r.peak.Load(); n > old && !r.peak.CompareAndSwap(old, n); old = r.peak.Load() {
	}
	r.started <- struct{}{}
	<-r.release
	r.running.Add(-1)
	return []float32{1}, nil
}
func (*concurrentCPURuntime) placement() string { return "CPU test" }
func (*concurrentCPURuntime) Close() error      { return nil }

func TestCPUTextModelsSerializeInference(t *testing.T) {
	lib := filepath.Join(t.TempDir(), "runtime")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(lib, nil, 0o600))
	synctest.Test(t, func(t *testing.T) {
		m, err := openModelsWithProbe(t.Context(), dir, lib, embedgpu.Report{}, io.Discard)
		require.NoError(t, err)
		rt := &concurrentCPURuntime{started: make(chan struct{}, 2), release: make(chan struct{})}
		m.openText = func(_, _ string, _ embedassets.ModelSpec) (*model, error) {
			return &model{runtime: rt, cpu: true}, nil
		}
		defer func() { require.NoError(t, m.Close()) }()
		done := make(chan error, 2)
		go func() { _, err := m.embedBatch(t.Context(), embedassets.TextModel, [][]int{{1}}); done <- err }()
		<-rt.started
		go func() { _, err := m.embedBatch(t.Context(), embedassets.ArcticXSModel, [][]int{{1}}); done <- err }()
		synctest.Wait()
		assert.Empty(t, rt.started)
		ctx, cancel := context.WithCancel(t.Context())
		canceled := make(chan error, 1)
		go func() { _, err := m.embedBatch(ctx, embedassets.ArcticXSModel, [][]int{{1}}); canceled <- err }()
		synctest.Wait()
		cancel()
		cancelErr := <-canceled
		close(rt.release)
		require.NoError(t, <-done)
		require.NoError(t, <-done)
		require.ErrorIs(t, cancelErr, context.Canceled)
		assert.EqualValues(t, 1, rt.peak.Load())
	})
}

func TestTextModelsHaveIndependentQueues(t *testing.T) {
	lib := filepath.Join(t.TempDir(), "runtime")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(lib, nil, 0o600))
	synctest.Test(t, func(t *testing.T) {
		m, err := openModelsWithProbe(t.Context(), dir, lib, embedgpu.Report{}, io.Discard)
		require.NoError(t, err)
		blocked := blockedRuntime{started: make(chan struct{}), release: make(chan struct{})}
		m.openText = func(_, _ string, spec embedassets.ModelSpec) (*model, error) {
			var rt textRuntime = widthRuntime(spec.Text.Dimensions)
			if spec.Name == embedassets.ArcticXSModel {
				rt = blocked
			}
			return &model{runtime: rt, tokenizer: &tokenizer{maxTokens: spec.Text.MaxTokens}, cpu: spec.Name == embedassets.ArcticXSModel}, nil
		}
		local := newLocal(m)
		arctic := modelBackend{local: local, name: embedassets.ArcticXSModel}
		done := make(chan error, 1)
		go func() {
			_, err := arctic.Encode(t.Context(), 0, []embedclient.Input{{Role: "document", Text: "arctic"}})
			done <- err
		}()
		defer func() { close(blocked.release); <-done; require.NoError(t, local.Close()) }()
		<-blocked.started
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		type result struct {
			vec [][]float32
			err error
		}
		resultCh := make(chan result, 1)
		go func() {
			vec, err := local.Encode(ctx, 0, []embedclient.Input{{Role: "document", Text: "nomic"}})
			resultCh <- result{vec, err}
		}()
		synctest.Wait()
		select {
		case got := <-resultCh:
			require.NoError(t, got.err)
			require.Len(t, got.vec, 1)
			require.Len(t, got.vec[0], 768)
		default:
			cancel()
			<-resultCh
			require.Fail(t, "nomic did not finish while arctic was blocked")
		}
	})
}

func TestServeRoutesTextModels(t *testing.T) {
	lib := filepath.Join(t.TempDir(), "runtime")
	require.NoError(t, os.WriteFile(lib, nil, 0o600))
	m, err := openModelsWithProbe(t.Context(), t.TempDir(), lib, embedgpu.Report{GOOS: "darwin", GOARCH: "arm64"}, io.Discard)
	require.NoError(t, err)
	m.openText = func(_, _ string, spec embedassets.ModelSpec) (*model, error) {
		return &model{runtime: widthRuntime(spec.Text.Dimensions), tokenizer: &tokenizer{maxTokens: spec.Text.MaxTokens}, cpu: spec.Name == embedassets.ArcticXSModel}, nil
	}
	var lowered atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	record, done := startServeWithModels(t, ctx, m, func() { lowered.Add(1) })
	defer func() { cancel(); require.NoError(t, <-done) }()
	base := record.Endpoint().BaseURL() + "/v1"
	for _, tc := range []struct {
		route, body, hint string
		width             int
	}{
		{"/embeddings", `{"model":"snowflake-arctic-embed:xs","input":"hello"}`, "1", 384},
		{"/embed", `{"model":"snowflake-arctic-embed-xs","inputs":[{"role":"document","text":"hello"}]}`, "1", 384},
		{"/embeddings", `{"model":"nomic-embed-text","input":"hello"}`, "", 768},
		{"/embed", `{"model":"nomic-embed-text","inputs":[{"role":"document","text":"hello"}]}`, "", 768},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+tc.route, strings.NewReader(tc.body))
		require.NoError(t, err)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		var data struct {
			Data []struct {
				Embedding []float32 `json:"embedding"`
			} `json:"data"`
		}
		require.Equal(t, http.StatusOK, res.StatusCode)
		require.NoError(t, json.NewDecoder(res.Body).Decode(&data))
		require.NoError(t, res.Body.Close())
		require.Len(t, data.Data, 1)
		assert.Len(t, data.Data[0].Embedding, tc.width)
		assert.Equal(t, tc.hint, res.Header.Get(embedclient.BatchItemsHeader))
	}
	assert.EqualValues(t, 0, lowered.Load())
	for _, tc := range []struct{ route, body string }{
		{"/embeddings", `{"model":"snowflake-arctic-embed-xs","dimensions":768,"input":"hello"}`},
		{"/embed", `{"model":"snowflake-arctic-embed-xs","dimensions":768,"inputs":[{"role":"document","text":"hello"}]}`},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+tc.route, strings.NewReader(tc.body))
		require.NoError(t, err)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusBadRequest, res.StatusCode)
		require.NoError(t, res.Body.Close())
	}
}

func TestPublicHandlerRoutesLocalModel(t *testing.T) {
	lib := filepath.Join(t.TempDir(), "runtime")
	require.NoError(t, os.WriteFile(lib, nil, 0o600))
	m, err := openModelsWithProbe(t.Context(), t.TempDir(), lib, embedgpu.Report{}, io.Discard)
	require.NoError(t, err)
	var loaded []string
	m.openText = func(_, _ string, spec embedassets.ModelSpec) (*model, error) {
		loaded = append(loaded, spec.Name)
		return &model{runtime: widthRuntime(spec.Text.Dimensions), tokenizer: &tokenizer{maxTokens: spec.Text.MaxTokens}, cpu: true}, nil
	}
	local := newLocal(m)
	defer func() { require.NoError(t, local.Close()) }()
	response := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/embed", strings.NewReader(`{"model":"snowflake-arctic-embed:xs","inputs":[{"role":"document","text":"hello"}]}`))
	Handler(local, []string{embedassets.TextModel, "snowflake-arctic-embed:xs"}).ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, []string{embedassets.ArcticXSModel}, loaded)
}

func TestTextPriorityByPlacement(t *testing.T) {
	for _, tc := range []struct {
		name     string
		nomicCPU bool
		order    []string
		want     []int
	}{
		{"Arctic CPU", false, []string{embedassets.ArcticXSModel}, []int{0}},
		{"Nomic CPU", true, []string{embedassets.TextModel}, []int{1}},
		{"Nomic GPU", false, []string{embedassets.TextModel}, []int{0}},
		{"Arctic then Nomic GPU", false, []string{embedassets.ArcticXSModel, embedassets.TextModel}, []int{0, 0}},
		{"Nomic GPU then Arctic", false, []string{embedassets.TextModel, embedassets.ArcticXSModel}, []int{0, 0}},
		{"Arctic then Nomic CPU", true, []string{embedassets.ArcticXSModel, embedassets.TextModel}, []int{0, 1}},
		{"Nomic CPU then Arctic", true, []string{embedassets.TextModel, embedassets.ArcticXSModel}, []int{1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lib := filepath.Join(t.TempDir(), "runtime")
			require.NoError(t, os.WriteFile(lib, nil, 0o600))
			m, err := openModelsWithProbe(t.Context(), t.TempDir(), lib, embedgpu.Report{}, io.Discard)
			require.NoError(t, err)
			defer func() { require.NoError(t, m.Close()) }()
			m.openText = func(_, _ string, spec embedassets.ModelSpec) (*model, error) {
				return &model{runtime: widthRuntime(spec.Text.Dimensions), cpu: spec.Name == embedassets.ArcticXSModel || tc.nomicCPU}, nil
			}
			lowered := 0
			m.onCPUText = func() { lowered++ }
			for i, name := range tc.order {
				_, err = m.textModelFor(t.Context(), name)
				require.NoError(t, err)
				assert.Equal(t, tc.want[i], lowered)
			}
		})
	}
}
