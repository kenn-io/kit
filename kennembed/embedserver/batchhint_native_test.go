package embedserver

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
)

// TestNativeFacesKeepPriority loads the real face models through the server
// with the CPU text hook installed. Face inference, on CoreML or the CPU, must
// never lower the process priority; only a CPU text engine may.
func TestNativeFacesKeepPriority(t *testing.T) {
	dir, library := os.Getenv("KIT_EMBED_TEST_DIR"), os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if dir == "" || library == "" {
		t.Skip("native face fixture is unset")
	}
	var lowered atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	data := t.TempDir()
	done := make(chan error, 1)
	go func() {
		done <- serve(
			ctx,
			Options{DataDir: data, Library: library, OnCPUText: func() { lowered.Add(1) }},
			func(ctx context.Context, _, library string) (engine, error) { return loadModels(ctx, dir, library) },
			daemon.Endpoint.ListenContext,
		)
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	store := daemon.RuntimeStore{Dir: data, Prefix: "kit-embed"}
	var record daemon.RuntimeRecord
	require.Eventually(t, func() bool {
		found, _, ok, err := daemon.Discover(t.Context(), store, daemon.DiscoverOptions{})
		if err != nil || !ok {
			return false
		}
		record = found
		return true
	}, 30*time.Second, 10*time.Millisecond)

	client, err := embedclient.New(embedclient.Options{
		Model:      embedconfig.Model{Name: "nomic-embed-text", Dimensions: 768, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone},
		Deployment: embedconfig.Deployment{BaseURL: record.Endpoint().BaseURL() + "/v1"},
	})
	require.NoError(t, err)
	photo, err := os.ReadFile(filepath.Join(dir, "faces", "commons-glenn-official.jpg"))
	require.NoError(t, err)
	result, err := client.EmbedFaces(t.Context(), photo, []embedclient.FaceBox{{X: .12, Y: .01, Width: .57, Height: .61}})
	require.NoError(t, err)
	require.Len(t, result.Data, 1)
	assert.Len(t, result.Data[0].Embedding, 512)
	assert.Equal(t, int32(0), lowered.Load(), "loading face models must not lower priority")
}
