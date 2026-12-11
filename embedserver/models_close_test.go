package embedserver

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// closeCounter is a textRuntime that counts Close calls.
type closeCounter struct {
	mu     sync.Mutex
	closes int
	events *[]string
}

func (c *closeCounter) infer(context.Context, []int) ([]float32, error) { return nil, nil }
func (c *closeCounter) placement() string                               { return "test" }
func (c *closeCounter) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closes++
	*c.events = append(*c.events, "runtime closed")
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
	m.openText = func(string, string) (*model, error) {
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
	m := openTestModels(t)
	var eventsMu sync.Mutex
	var events []string
	record := func(e string) {
		eventsMu.Lock()
		defer eventsMu.Unlock()
		events = append(events, e)
	}
	runtime := &closeCounter{events: &events}
	loading := make(chan struct{})
	closeStarted := make(chan struct{})
	m.openText = func(string, string) (*model, error) {
		close(loading)
		<-closeStarted
		record("load done")
		return &model{runtime: runtime}, nil
	}
	loaded := make(chan error, 1)
	go func() {
		_, err := m.textModel()
		loaded <- err
	}()
	<-loading
	closed := make(chan error, 1)
	go func() {
		close(closeStarted)
		err := m.Close()
		record("close returned")
		closed <- err
	}()
	require.NoError(t, <-loaded)
	require.NoError(t, <-closed)
	eventsMu.Lock()
	defer eventsMu.Unlock()
	assert.Equal(t, []string{"load done", "runtime closed", "close returned"}, events)
	assert.Equal(t, 1, runtime.closes)
}
