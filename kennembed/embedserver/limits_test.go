package embedserver

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
)

func TestLocalBackpressure(t *testing.T) {
	const query = `{"model":"org/query","inputs":[{"role":"query","text":"q"}]}`
	for _, tc := range []struct {
		name   string
		limits Limits
	}{
		{"requests", Limits{MaxPendingRequests: 1}},
		{"inputs", Limits{MaxPendingInputs: 2}},
		{"tokens", Limits{MaxPendingTokens: 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := openTestModels(t)
			started, release := make(chan struct{}, 1), make(chan struct{})
			m.openText = func(context.Context, string, string, string) (*model, error) {
				return newModel(blockingBatchRuntime{&blockingTextRuntime{
					budget:     10,
					onTokenize: func(text string) ([]int, error) { return make([]int, len(text)), nil },
					onInferBatch: func(_ context.Context, ids [][]int) ([][]float32, error) {
						if len(ids) == 2 {
							started <- struct{}{}
							<-release
						}
						out := make([][]float32, len(ids))
						for i := range out {
							out[i] = []float32{1, 0, 0, 0}
						}
						return out, nil
					},
				}}), nil
			}
			ctx, cancel := context.WithCancel(t.Context())
			_, record, done := startServeWithOptions(t, ctx, Options{DataDir: t.TempDir(), Limits: tc.limits}, m, daemon.Endpoint.ListenContext)
			t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
			finish := sync.OnceFunc(func() { close(release) })
			defer finish()
			call := func(route, body string, want int) string {
				t.Helper()
				method := http.MethodPost
				if body == "" {
					method = http.MethodGet
				}
				req, err := http.NewRequestWithContext(ctx, method, record.Endpoint().BaseURL()+route, strings.NewReader(body))
				require.NoError(t, err)
				res, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				defer res.Body.Close()
				data, err := io.ReadAll(res.Body)
				require.NoError(t, err)
				require.Equal(t, want, res.StatusCode, string(data))
				if want == 429 {
					assert.Equal(t, "1", res.Header.Get("Retry-After"))
					assert.Equal(t, "kennembed", res.Header.Get("Server"))
				} else {
					assert.Empty(t, res.Header.Get("Retry-After"))
				}
				return string(data)
			}
			bulk := startEmbeddingRequest(t, record, "/v1/embeddings", `{"input":["ab","cd"]}`)
			<-started
			assert.Contains(t, call("/v1/embed", query, 429), "rate_limited")
			call("/v1/embeddings", `{"input":"q"}`, 429)
			call("/api/ping", "", 200)
			call("/v1/models", "", 200)
			if tc.limits.MaxPendingRequests > 0 {
				call("/v1/faces", "{}", 429)
			}
			finish()
			require.NoError(t, <-bulk)
			if tc.limits.MaxPendingTokens > 0 {
				call("/v1/embeddings", `{"input":["abc","de"]}`, 413)
				assert.Contains(t, call("/v1/embed", strings.Replace(query, `"q"`, `"abcde"`, 1), 413), "input_too_long")
			}
			if tc.limits.MaxPendingInputs > 0 {
				call("/v1/embeddings", `{"input":["a","b","c"]}`, 413)
				call("/v1/faces", `{"boxes":[{},{},{}]}`, 413)
			}
			call("/v1/embed", query, 200)
			call("/v1/embeddings", `{"input":["ab","cd"]}`, 200)
		})
	}
}

func TestGPUAdmissionAcrossModels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := openTestModels(t)
		m.setLimits(Limits{MaxGPUBatches: 1})
		defer func() { require.NoError(t, m.Close()) }()
		f := &batchFake{budget: 1, started: make(chan [][]int, 8), release: make(chan struct{})}
		m.openText = func(context.Context, string, string, string) (*model, error) {
			return newModel(blockingBatchRuntime{&blockingTextRuntime{budget: 1, onInferBatch: f.embedBatch}}), nil
		}
		a, err := m.textModelFor(t.Context(), "org/a")
		require.NoError(t, err)
		b, err := m.textModelFor(t.Context(), "org/b")
		require.NoError(t, err)
		bulk := startEmbed(t.Context(), a.batches, inputs(100, 3, 1))
		<-f.started
		ctx, cancel := context.WithCancel(t.Context())
		queued := startEmbed(ctx, b.batches, inputs(200, 1, 1))
		synctest.Wait()
		assert.Empty(t, f.started)
		cancel()
		require.ErrorIs(t, (<-queued).err, context.Canceled)
		short := startEmbed(t.Context(), a.batches, inputs(1, 1, 1))
		synctest.Wait()
		f.release <- struct{}{}
		assert.Equal(t, [][]int{{1}}, <-f.started)
		close(f.release)
		require.NoError(t, (<-short).err)
		require.NoError(t, (<-bulk).err)
		synctest.Wait()
		assert.Equal(t, 1, f.peak)
		assert.Len(t, f.batches, 4)
	})
}

func TestRatePerInstance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := Limits{RequestsPerSecond: 2}
		a := newAdmission(l)
		for range 2 {
			r, err := a.begin()
			require.NoError(t, err)
			r.release()
		}
		_, err := a.begin()
		require.ErrorIs(t, err, errBusy)
		other, err := newAdmission(l).begin()
		require.NoError(t, err)
		other.release()
		time.Sleep(time.Second / 2)
		next, err := a.begin()
		require.NoError(t, err)
		next.release()
	})
}

func TestConcurrentModelLoads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := openTestModels(t)
		m.setLimits(Limits{})
		defer func() { require.NoError(t, m.Close()) }()
		started := make(chan string, 3)
		release := make(chan struct{})
		m.openText = func(_ context.Context, _, _, name string) (*model, error) {
			started <- name
			<-release
			return newModel(&closeCounter{}), nil
		}
		load := func(ctx context.Context, name string) <-chan error {
			done := make(chan error, 1)
			go func() { _, err := m.textModelFor(ctx, name); done <- err }()
			return done
		}
		first := load(t.Context(), "org/a")
		require.Equal(t, "org/a", <-started)
		ctx, cancel := context.WithCancel(t.Context())
		second := load(ctx, "org/b")
		synctest.Wait()
		assert.Empty(t, started)
		cancel()
		require.ErrorIs(t, <-second, context.Canceled)
		close(release)
		require.NoError(t, <-first)
		require.NoError(t, <-load(t.Context(), "org/b"))
		assert.Equal(t, "org/b", <-started)
	})
}
