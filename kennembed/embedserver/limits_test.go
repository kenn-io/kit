package embedserver

import (
	"context"
	"encoding/json/v2"
	"errors"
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
	const query = `{"model":"nomic-embed-text","inputs":[{"role":"query","text":"q"}]}`
	for _, tc := range []struct {
		name   string
		limits Limits
	}{
		{"requests", Limits{MaxPendingRequests: 16}},
		{"residency", Limits{}},
		{"inputs", Limits{MaxPendingInputs: 64}},
		{"tokens", Limits{MaxPendingTokens: 65536, MaxPendingInputs: 256, MaxGPUBatches: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := openTestModels(t)
			started, release := make(chan struct{}), make(chan struct{})
			admitted := make(chan struct{}, tc.limits.MaxPendingRequests)
			var signal sync.Once
			m.openText = func(context.Context, string, string, string) (*model, error) {
				return newModel(blockingBatchRuntime{&blockingTextRuntime{
					budget: 1024,
					onTokenize: func(text string) ([]int, error) {
						if text == "bulk document" {
							admitted <- struct{}{}
						}
						return make([]int, len(strings.Fields(text))+2), nil
					},
					onInferBatch: func(_ context.Context, ids [][]int) ([][]float32, error) {
						signal.Do(func() { close(started) })
						<-release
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
				if method == http.MethodPost {
					req.Header.Set("Content-Type", "application/json")
				}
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
			chunks := func(n int) string {
				chunk := `"` + strings.Repeat(" water", 2046) + `"`
				return `{"input":[` + strings.Repeat(chunk+",", n-1) + chunk + `]}`
			}
			body := `{"input":["ab","cd"]}`
			if tc.name == "inputs" {
				body = `{"input":[` + strings.Repeat(`"passage",`, 63) + `"passage"]}`
			}
			if tc.limits.MaxPendingTokens > 0 {
				body = chunks(32)
			}
			bulk := make([]<-chan error, max(1, tc.limits.MaxPendingRequests))
			if tc.name == "requests" {
				body = `{"input":"bulk document"}`
			}
			for i := range bulk {
				bulk[i] = startEmbeddingRequest(t, record, "/v1/embeddings", body)
			}
			for range tc.limits.MaxPendingRequests {
				<-admitted
			}
			<-started
			if tc.name == "residency" {
				call("/v1/embeddings", `{"model":"org/other","input":"q"}`, 429)
			} else {
				assert.Contains(t, call("/v1/embed", query, 429), "rate_limited")
				call("/v1/embeddings", `{"input":"q"}`, 429)
			}
			if tc.limits.MaxPendingTokens > 0 {
				// A 33-chunk batch cannot fit even after the active 32 chunks finish.
				call("/v1/embeddings", chunks(33), 413)
			}
			var ping pingResponse
			require.NoError(t, json.Unmarshal([]byte(call("/api/ping", "", 200)), &ping))
			if tc.name == "tokens" {
				assert.Equal(t, pressure{PendingRequests: 1, PendingInputs: 32, PendingTokens: 65536, ActiveGPUBatches: 1, QueuedInputs: 31, QueuedTokens: 63488, LoadedModels: 1, RejectedRequests: 3}, ping.Pressure)
			}
			call("/v1/models", "", 200)
			if tc.limits.MaxPendingRequests > 0 {
				assert.Equal(t, 16, ping.Pressure.PendingRequests)
				call("/v1/faces", "{}", 429)
			}
			finish()
			for _, done := range bulk {
				require.NoError(t, <-done)
			}
			if tc.limits.MaxPendingTokens > 0 {
				call("/v1/embeddings", chunks(33), 413)
				call("/v1/embeddings", chunks(32), 200)
			}
			if tc.name == "inputs" {
				call("/v1/embeddings", strings.Replace(body, `]`, `,"passage"]`, 1), 413)
				item := `{"role":"document","text":"passage"}`
				batch := `{"model":"nomic-embed-text","inputs":[` + strings.Repeat(item+",", 64) + item + `]}`
				assert.Contains(t, call("/v1/embed", batch, 413), "input_too_long")
				call("/v1/faces", `{"boxes":[`+strings.Repeat("{},", 64)+`{}]}`, 413)
			}
			if tc.name == "residency" {
				call("/v1/embeddings", `{"model":"org/other","input":"q"}`, 200)
				require.NoError(t, json.Unmarshal([]byte(call("/api/ping", "", 200)), &ping))
				assert.Equal(t, pressure{LoadedModels: 1, Evictions: 1, RejectedRequests: 1}, ping.Pressure)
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
		l := Limits{RequestsPerSecond: 20, MaxPendingRequests: 1}
		a, err := newAdmission(l)
		require.NoError(t, err)
		for range l.RequestsPerSecond {
			r, err := a.begin()
			require.NoError(t, err)
			r.release()
		}
		_, err = a.begin()
		require.ErrorIs(t, err, errBusy)
		assert.Zero(t, a.snapshot(nil).PendingRequests)
		second, err := newAdmission(l)
		require.NoError(t, err)
		other, err := second.begin()
		require.NoError(t, err)
		other.release()
		time.Sleep(time.Second / time.Duration(l.RequestsPerSecond))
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

func TestResidentModelEviction(t *testing.T) {
	m := openTestModels(t)
	events := make(chan string, 16)
	m.openText = func(_ context.Context, _, _, name string) (*model, error) {
		events <- "open " + name
		if name == "org/missing" {
			return nil, errors.New("model unavailable")
		}
		return newModel(&closeCounter{record: func(string) { events <- "close " + name }}), nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	_, record, done := startServeWithOptions(t, ctx, Options{DataDir: t.TempDir(), Limits: Limits{MaxResidentModels: 2}}, m, daemon.Endpoint.ListenContext)
	defer func() { cancel(); require.NoError(t, <-done) }()
	post := func(name string, status int) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, record.Endpoint().BaseURL()+"/v1/embeddings", strings.NewReader(`{"model":"`+name+`","input":"q"}`))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, status, res.StatusCode)
	}
	post("nomic-embed-text", 200)
	post("org/b", 200)
	post("nomic-embed-text:latest", 200)
	post("org/c", 200)
	post("org/missing", 424)
	post("org/d", 200)
	// The alias refreshed Nomic. The failed load left room to open D without evicting C.
	post("org/c", 200)
	want := []string{"open nomic-embed-text", "open org/b", "close org/b", "open org/c", "close nomic-embed-text", "open org/missing", "open org/d"}
	require.Len(t, events, len(want))
	for _, event := range want {
		assert.Equal(t, event, <-events)
	}
}

func TestCanceledLoadReleasesCapacity(t *testing.T) {
	m := openTestModels(t)
	defer func() { require.NoError(t, m.Close()) }()
	m.setLimits(Limits{})
	a, err := newAdmission(Limits{})
	require.NoError(t, err)
	started := make(chan struct{})
	m.openText = func(ctx context.Context, _, _, name string) (*model, error) {
		if name == "org/a" {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return newModel(&closeCounter{}), nil
	}
	load := func(ctx context.Context, name string) error {
		r, err := a.begin()
		if err != nil {
			return err
		}
		defer r.release()
		_, err = m.textModelFor(context.WithValue(ctx, reservationKey{}, r), name)
		return err
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- load(ctx, "org/a") }()
	<-started
	assert.Equal(t, pressure{ActiveLoads: 1, PendingRequests: 1}, a.snapshot(m))
	require.ErrorIs(t, load(t.Context(), "org/b"), errBusy)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	assert.Equal(t, pressure{}, a.snapshot(m))
	require.NoError(t, load(t.Context(), "org/b"))
	assert.Equal(t, pressure{LoadedModels: 1}, a.snapshot(m))
}
