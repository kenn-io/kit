package embedserver

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedassets"
)

// closeCounter is a textRuntime that counts Close calls.
type closeCounter struct {
	closes int
	dims   int
	cpu    bool
	record func(string)
}

func (c *closeCounter) tokenize(string) ([]int, error) { return []int{1}, nil }

func (c *closeCounter) infer(context.Context, []int) ([]float32, error) {
	n := c.dims
	if n <= 0 {
		n = 4
	}
	v := make([]float32, n)
	v[0] = 1
	return v, nil
}

func (c *closeCounter) dimensions() int {
	if c.dims > 0 {
		return c.dims
	}
	return 4
}

func (c *closeCounter) isCPU() bool       { return c.cpu }
func (c *closeCounter) placement() string { return "test" }

func (c *closeCounter) Close() error {
	c.closes++
	if c.record != nil {
		c.record("runtime closed")
	}
	return nil
}

func openTestModels(t *testing.T) *models {
	t.Helper()
	library := filepath.Join(t.TempDir(), "runtime")
	require.NoError(t, os.WriteFile(library, nil, 0o600))
	m, err := openModels(t.TempDir(), library, io.Discard)
	require.NoError(t, err)
	return m
}

func TestModelsRejectTextAfterClose(t *testing.T) {
	m := openTestModels(t)
	m.openText = func(context.Context, string, string, string) (*model, error) {
		require.Fail(t, "a closed engine loaded the text model")
		return nil, nil
	}
	require.NoError(t, m.Close())
	_, err := m.tokenize(t.Context(), "text")
	require.ErrorIs(t, err, errModelsClosed)
	_, err = m.embedBatch(t.Context(), [][]int{{1}})
	require.ErrorIs(t, err, errModelsClosed)
}

// Close during the first text-model load waits for the load and closes the
// runtime it produced, once.
func TestModelsCloseWaitsForLoadInProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := openTestModels(t)
		var events []string
		var eventsMu sync.Mutex
		record := func(e string) {
			eventsMu.Lock()
			defer eventsMu.Unlock()
			events = append(events, e)
		}
		runtime := &closeCounter{record: record}
		release := make(chan struct{})
		m.openText = func(context.Context, string, string, string) (*model, error) {
			<-release
			record("load done")
			return newModel(runtime), nil
		}
		loaded := make(chan error, 1)
		go func() {
			_, err := m.textModel(t.Context())
			loaded <- err
		}()
		// The load holds the text lock and waits for release.
		synctest.Wait()
		closed := make(chan error, 1)
		go func() {
			err := m.Close()
			record("close returned")
			closed <- err
		}()
		// Close is now waiting for the text lock behind the blocked load.
		synctest.Wait()
		select {
		case <-closed:
			require.Fail(t, "Close returned while the text model was still loading")
		default:
		}
		close(release)
		require.NoError(t, <-loaded)
		require.NoError(t, <-closed)
		eventsMu.Lock()
		defer eventsMu.Unlock()
		assert.Equal(t, []string{"load done", "runtime closed", "close returned"}, events)
		assert.Equal(t, 1, runtime.closes)
	})
}

func TestModelsCancelWhileWaitingForTextLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := openTestModels(t)
		release := make(chan struct{})
		m.openText = func(context.Context, string, string, string) (*model, error) {
			<-release
			return newModel(&closeCounter{}), nil
		}
		loading := make(chan error, 1)
		go func() {
			_, err := m.textModel(t.Context())
			loading <- err
		}()
		synctest.Wait()

		ctx, cancel := context.WithCancel(t.Context())
		waiting := make(chan error, 1)
		go func() {
			_, err := m.tokenize(ctx, "hello")
			waiting <- err
		}()
		synctest.Wait()

		cancel()
		synctest.Wait()
		select {
		case err := <-waiting:
			require.ErrorIs(t, err, context.Canceled)
		default:
			close(release)
			<-loading
			require.Fail(t, "tokenize remained blocked on textLock after ctx was canceled")
		}

		close(release)
		require.NoError(t, <-loading)
		require.NoError(t, m.Close())
	})
}

func TestModelsFaceCanceledBeforeLoad(t *testing.T) {
	m := openTestModels(t)
	defer func() { require.NoError(t, m.Close()) }()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := m.face(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, m.faceSlots[embedassets.FaceModel].model)
}

func TestModelsPerModelSlotsDynamicAndCPUReporting(t *testing.T) {
	m := openTestModels(t)
	rtA := &closeCounter{dims: 1024, cpu: false}
	rtB := &closeCounter{dims: 256, cpu: true}
	var loaded []string
	m.openText = func(_ context.Context, _, _, name string) (*model, error) {
		loaded = append(loaded, name)
		if name == "org/model-b:Q8_0" {
			return newModel(rtB), nil
		}
		return newModel(rtA), nil
	}

	_, err := m.textModelFor(t.Context(), "invalid-bare-name")
	require.ErrorContains(t, err, "unknown text model")
	_, err = m.faceModelFor(t.Context(), "no-such-face-model")
	require.ErrorContains(t, err, "unknown face model")

	local := newLocal(m)
	assert.False(t, local.IsCPU())

	// Default aliases share one slot.
	m1, err := m.textModelFor(t.Context(), "nomic-embed-text")
	require.NoError(t, err)
	m2, err := m.textModelFor(t.Context(), "nomic-embed-text:v1.5")
	require.NoError(t, err)
	assert.Same(t, m1, m2)
	assert.False(t, local.IsCPU())
	assert.Equal(t, 1024, m1.dimensions())

	// Second distinct HF model gets its own slot and updates IsCPU.
	m3, err := m.textModelFor(t.Context(), "org/model-b:Q8_0")
	require.NoError(t, err)
	assert.NotSame(t, m1, m3)
	assert.Equal(t, 256, m3.dimensions())
	assert.True(t, local.IsCPU())
	assert.True(t, m.isCPUFor("org/model-b:Q8_0"))
	assert.False(t, m.isCPUFor("nomic-embed-text"))
	assert.Len(t, loaded, 2)

	require.NoError(t, m.Close())
	assert.Equal(t, 1, rtA.closes)
	assert.Equal(t, 1, rtB.closes)
	_, err = m.textModelFor(t.Context(), embedassets.TextModel)
	require.ErrorIs(t, err, errModelsClosed)
	_, err = m.faceModelFor(t.Context(), embedassets.FaceModel)
	require.ErrorIs(t, err, errModelsClosed)
}

type blockingTextRuntime struct {
	cc           closeCounter
	onTokenize   func(string) ([]int, error)
	onInfer      func(context.Context, []int) ([]float32, error)
	onInferBatch func(context.Context, [][]int) ([][]float32, error)
	budget       int
}

func (r *blockingTextRuntime) tokenize(text string) ([]int, error) {
	if r.onTokenize != nil {
		return r.onTokenize(text)
	}
	return r.cc.tokenize(text)
}

func (r *blockingTextRuntime) infer(ctx context.Context, ids []int) ([]float32, error) {
	if r.onInfer != nil {
		return r.onInfer(ctx, ids)
	}
	return r.cc.infer(ctx, ids)
}

func (r *blockingTextRuntime) dimensions() int   { return r.cc.dimensions() }
func (r *blockingTextRuntime) isCPU() bool       { return r.cc.isCPU() }
func (r *blockingTextRuntime) placement() string { return r.cc.placement() }
func (r *blockingTextRuntime) Close() error      { return r.cc.Close() }

type blockingBatchRuntime struct {
	*blockingTextRuntime
}

func (r blockingBatchRuntime) inferBatch(ctx context.Context, ids [][]int) ([][]float32, error) {
	return r.onInferBatch(ctx, ids)
}

func (r blockingBatchRuntime) batchTokens() int { return r.budget }

func TestModelCloseWaitsForActiveCPUInferenceAndRejectsNewCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := openTestModels(t)
		var events []string
		var eventsMu sync.Mutex
		record := func(e string) {
			eventsMu.Lock()
			defer eventsMu.Unlock()
			events = append(events, e)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		rt := &blockingTextRuntime{
			cc: closeCounter{dims: 4, cpu: true, record: record},
			onInfer: func(_ context.Context, _ []int) ([]float32, error) {
				close(entered)
				<-release
				record("infer done")
				return []float32{1, 0, 0, 0}, nil
			},
		}
		m.openText = func(context.Context, string, string, string) (*model, error) {
			return newModel(rt), nil
		}

		// Preload the model, then hold a direct handle too to exercise both *models and *model rejection.
		mdl, err := m.textModelFor(t.Context(), "nomic-embed-text")
		require.NoError(t, err)

		inferDone := make(chan error, 1)
		go func() {
			_, _, _, err := m.embedAllFor(t.Context(), "nomic-embed-text", 0, []string{"hello"})
			inferDone <- err
		}()
		<-entered

		closed := make(chan error, 1)
		go func() {
			err := m.Close()
			record("close returned")
			closed <- err
		}()
		synctest.Wait()

		select {
		case <-closed:
			require.Fail(t, "Close returned while CPU inference was still running")
		default:
		}
		assert.Zero(t, rt.cc.closes, "runtime must not be freed while CPU inference is active")

		// New operations on the model and on *models must fail immediately while Close waits.
		_, err = mdl.tokenize(t.Context(), "new")
		require.ErrorIs(t, err, errModelsClosed)
		_, _, err = mdl.embed(t.Context(), "new")
		require.ErrorIs(t, err, errModelsClosed)
		_, _, err = mdl.embedAll(t.Context(), []string{"new"})
		require.ErrorIs(t, err, errModelsClosed)
		_, err = mdl.inferBatch(t.Context(), [][]int{{1}})
		require.ErrorIs(t, err, errModelsClosed)
		_, _, _, err = m.embedAllFor(t.Context(), "nomic-embed-text", 0, []string{"new"})
		require.ErrorIs(t, err, errModelsClosed)

		close(release)
		require.NoError(t, <-inferDone)
		require.NoError(t, <-closed)

		eventsMu.Lock()
		defer eventsMu.Unlock()
		assert.Equal(t, []string{"infer done", "runtime closed", "close returned"}, events)
		assert.Equal(t, 1, rt.cc.closes)
	})
}

func TestModelCloseWaitsForActiveTokenizationAndRejectsNewCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := openTestModels(t)
		var events []string
		var eventsMu sync.Mutex
		record := func(e string) {
			eventsMu.Lock()
			defer eventsMu.Unlock()
			events = append(events, e)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		rt := &blockingTextRuntime{
			cc: closeCounter{dims: 4, cpu: true, record: record},
			onTokenize: func(string) ([]int, error) {
				close(entered)
				<-release
				record("tokenize done")
				return []int{1, 2}, nil
			},
		}
		m.openText = func(context.Context, string, string, string) (*model, error) {
			return newModel(rt), nil
		}

		mdl, err := m.textModelFor(t.Context(), "nomic-embed-text")
		require.NoError(t, err)

		tokDone := make(chan error, 1)
		go func() {
			_, err := m.tokenize(t.Context(), "hello")
			tokDone <- err
		}()
		<-entered

		closed := make(chan error, 1)
		go func() {
			err := m.Close()
			record("close returned")
			closed <- err
		}()
		synctest.Wait()

		select {
		case <-closed:
			require.Fail(t, "Close returned while tokenization was still running")
		default:
		}
		assert.Zero(t, rt.cc.closes, "runtime must not be freed while tokenization is active")

		_, err = mdl.tokenize(t.Context(), "new")
		require.ErrorIs(t, err, errModelsClosed)
		_, _, err = mdl.embedAll(t.Context(), []string{"new"})
		require.ErrorIs(t, err, errModelsClosed)

		close(release)
		require.NoError(t, <-tokDone)
		require.NoError(t, <-closed)

		eventsMu.Lock()
		defer eventsMu.Unlock()
		assert.Equal(t, []string{"tokenize done", "runtime closed", "close returned"}, events)
		assert.Equal(t, 1, rt.cc.closes)
	})
}

func TestModelsCloseDuringMultiModelLoadStopsBeforeInference(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := openTestModels(t)
		var events []string
		var eventsMu sync.Mutex
		record := func(e string) {
			eventsMu.Lock()
			defer eventsMu.Unlock()
			events = append(events, e)
		}
		rt := &blockingTextRuntime{
			cc: closeCounter{dims: 4, cpu: true, record: record},
			onInfer: func(context.Context, []int) ([]float32, error) {
				record("unexpected infer")
				return []float32{1, 0, 0, 0}, nil
			},
		}
		entered := make(chan struct{})
		release := make(chan struct{})
		m.openText = func(context.Context, string, string, string) (*model, error) {
			close(entered)
			<-release
			record("load done")
			return newModel(rt), nil
		}

		reqDone := make(chan error, 1)
		go func() {
			_, _, _, err := m.embedAllFor(t.Context(), "org/custom:Q8_0", 0, []string{"hello"})
			reqDone <- err
		}()
		<-entered

		closed := make(chan error, 1)
		go func() {
			err := m.Close()
			record("close returned")
			closed <- err
		}()
		synctest.Wait()

		select {
		case <-closed:
			require.Fail(t, "Close returned while model load was still in progress")
		default:
		}

		close(release)
		require.NoError(t, <-closed)
		err := <-reqDone
		// The request either succeeded before Close began draining or was rejected with errModelsClosed;
		// either way, Close freed the runtime exactly once and never concurrently with inference.
		if err != nil {
			require.ErrorIs(t, err, errModelsClosed)
		}
		assert.Equal(t, 1, rt.cc.closes)
		eventsMu.Lock()
		defer eventsMu.Unlock()
		assert.Equal(t, "load done", events[0])
		assert.Equal(t, "close returned", events[len(events)-1])
	})
}

func TestModelClosePreservesConcurrentGPUBatching(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var running, peak int
		bothRunning := make(chan struct{})
		var once sync.Once
		release := make(chan struct{})

		base := &blockingTextRuntime{
			cc:     closeCounter{dims: 4, cpu: false},
			budget: 16,
			onInferBatch: func(_ context.Context, ids [][]int) ([][]float32, error) {
				mu.Lock()
				running++
				if running > peak {
					peak = running
				}
				if running == 2 {
					once.Do(func() { close(bothRunning) })
				}
				mu.Unlock()
				<-release
				mu.Lock()
				running--
				mu.Unlock()
				out := make([][]float32, len(ids))
				for i := range ids {
					out[i] = []float32{1, 0, 0, 0}
				}
				return out, nil
			},
		}
		mdl := newModel(blockingBatchRuntime{base})

		err1 := make(chan error, 1)
		err2 := make(chan error, 1)
		go func() { _, _, err := mdl.embedAll(t.Context(), []string{"a"}); err1 <- err }()
		go func() { _, _, err := mdl.embedAll(t.Context(), []string{"b"}); err2 <- err }()

		<-bothRunning
		assert.Equal(t, 2, peak, "GPU batching must run concurrent batches")

		closed := make(chan error, 1)
		go func() { closed <- mdl.Close() }()
		synctest.Wait()

		select {
		case <-closed:
			require.Fail(t, "Close returned while GPU batches were running")
		default:
		}
		assert.Zero(t, base.cc.closes)

		_, _, err := mdl.embedAll(t.Context(), []string{"c"})
		require.ErrorIs(t, err, errModelsClosed)

		close(release)
		require.NoError(t, <-err1)
		require.NoError(t, <-err2)
		require.NoError(t, <-closed)
		assert.Equal(t, 1, base.cc.closes)
	})
}

func TestModelCPUWaiterHonorsCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		rt := &blockingTextRuntime{
			cc: closeCounter{dims: 4, cpu: true},
			onInfer: func(_ context.Context, _ []int) ([]float32, error) {
				select {
				case <-entered:
				default:
					close(entered)
				}
				<-release
				return []float32{1, 0, 0, 0}, nil
			},
		}
		mdl := newModel(rt)
		defer func() { require.NoError(t, mdl.Close()) }()

		// Request 1 holds the single CPU slot inside infer.
		firstDone := make(chan error, 1)
		go func() {
			_, _, err := mdl.embedAll(t.Context(), []string{"slow"})
			firstDone <- err
		}()
		<-entered

		// Request 2 blocks waiting for the CPU slot in embedAll, embed, and inferBatch;
		// canceling its context must return promptly while request 1 is still blocked.
		for _, tc := range []struct {
			name string
			call func(context.Context) error
		}{
			{"embedAll", func(ctx context.Context) error { _, _, err := mdl.embedAll(ctx, []string{"wait"}); return err }},
			{"embed", func(ctx context.Context) error { _, _, err := mdl.embed(ctx, "wait"); return err }},
			{"inferBatch", func(ctx context.Context) error { _, err := mdl.inferBatch(ctx, [][]int{{1}}); return err }},
		} {
			ctx, cancel := context.WithCancel(t.Context())
			waiterDone := make(chan error, 1)
			go func() { waiterDone <- tc.call(ctx) }()
			synctest.Wait()

			select {
			case err := <-waiterDone:
				require.FailNowf(t, "waiter returned before cancellation", "%s: %v", tc.name, err)
			default:
			}

			cancel()
			synctest.Wait()
			select {
			case err := <-waiterDone:
				require.ErrorIs(t, err, context.Canceled, tc.name)
			default:
				close(release)
				<-firstDone
				require.FailNowf(t, "canceled CPU waiter stayed blocked on serial slot", "%s", tc.name)
			}
		}

		close(release)
		require.NoError(t, <-firstDone)
	})
}

func TestModelsCancelDownloadSkipsLoadAndReleasesSlotLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := openTestModels(t)
		defer func() { require.NoError(t, m.Close()) }()

		started := make(chan struct{})
		var loadAttempts int
		var mu sync.Mutex
		m.openText = func(ctx context.Context, _, _, _ string) (*model, error) {
			mu.Lock()
			loadAttempts++
			attempt := loadAttempts
			mu.Unlock()
			if attempt == 1 {
				close(started)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return newModel(&closeCounter{dims: 4, cpu: true}), nil
		}

		ctx, cancel := context.WithCancel(t.Context())
		firstDone := make(chan error, 1)
		go func() {
			_, err := m.textModelFor(ctx, "org/slow:Q8_0")
			firstDone <- err
		}()
		<-started

		cancel()
		require.ErrorIs(t, <-firstDone, context.Canceled)

		// The slot lock must be released and no model stored, so a later caller succeeds immediately.
		mdl, err := m.textModelFor(t.Context(), "org/slow:Q8_0")
		require.NoError(t, err)
		require.NotNil(t, mdl)
		assert.Equal(t, 2, loadAttempts)
	})
}

func TestArcticAliasesShareSlotAndRequireFullWidth(t *testing.T) {
	m := openTestModels(t)
	loads := 0
	m.openText = func(context.Context, string, string, string) (*model, error) {
		loads++
		return newModel(&closeCounter{dims: 384, cpu: true}), nil
	}
	defer func() { require.NoError(t, m.Close()) }()
	_, _, _, err := m.embedAllFor(t.Context(), embedassets.ArcticXSModel, 384, []string{"one"})
	require.NoError(t, err)
	_, _, _, err = m.embedAllFor(t.Context(), "snowflake-arctic-embed:xs", 128, []string{"two"})
	require.ErrorContains(t, err, "dimensions must be 0 or 384")
	assert.Equal(t, 1, loads)
}

func TestDefaultArcticRequiresFullWidth(t *testing.T) {
	m := openTestModels(t)
	m.defaultModel = embedassets.ArcticXSModel
	m.openText = func(context.Context, string, string, string) (*model, error) {
		return newModel(&closeCounter{dims: 384, cpu: true}), nil
	}
	defer func() { require.NoError(t, m.Close()) }()
	_, _, _, err := m.embedAllFor(t.Context(), "", 128, []string{"one"})
	require.ErrorContains(t, err, "dimensions must be 0 or 384")
}

func TestArcticCPUDoesNotLowerProcessPriority(t *testing.T) {
	m := openTestModels(t)
	m.openText = func(context.Context, string, string, string) (*model, error) {
		return newModel(&closeCounter{dims: 384, cpu: true}), nil
	}
	calls := 0
	m.onCPUText = func() { calls++ }
	defer func() { require.NoError(t, m.Close()) }()
	_, err := m.textModelFor(t.Context(), embedassets.ArcticXSModel)
	require.NoError(t, err)
	assert.Zero(t, calls)
	_, err = m.textModelFor(t.Context(), embedassets.TextModel)
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
}
