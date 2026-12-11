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
	record func(string)
}

func (c *closeCounter) infer(context.Context, []int) ([]float32, error) { return nil, nil }
func (c *closeCounter) placement() string                               { return "test" }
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
	m.openText = func(string, string, embedassets.ModelSpec) (*model, error) {
		require.Fail(t, "a closed engine loaded the text model")
		return nil, nil
	}
	require.NoError(t, m.Close())
	_, err := m.tokenize(t.Context(), embedassets.TextModel, "text")
	require.ErrorIs(t, err, errModelsClosed)
	_, err = m.embedBatch(t.Context(), embedassets.TextModel, [][]int{{1}})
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
		m.openText = func(string, string, embedassets.ModelSpec) (*model, error) {
			<-release
			record("load done")
			return &model{runtime: runtime}, nil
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
		m.openText = func(string, string, embedassets.ModelSpec) (*model, error) {
			<-release
			return &model{runtime: &closeCounter{}, tokenizer: &tokenizer{}}, nil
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
			_, err := m.tokenize(ctx, embedassets.TextModel, "hello")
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

func TestModelsPerModelSlotsRejectUnknownAndClosed(t *testing.T) {
	m := openTestModels(t)
	_, err := m.textModelFor(t.Context(), "no-such-text-model")
	require.ErrorContains(t, err, "unknown text model")
	_, err = m.faceModelFor(t.Context(), "no-such-face-model")
	require.ErrorContains(t, err, "unknown face model")

	require.NoError(t, m.Close())
	_, err = m.textModelFor(t.Context(), embedassets.TextModel)
	require.ErrorIs(t, err, errModelsClosed)
	_, err = m.faceModelFor(t.Context(), embedassets.FaceModel)
	require.ErrorIs(t, err, errModelsClosed)
}
