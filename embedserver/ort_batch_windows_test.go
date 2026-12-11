package embedserver

import (
	"context"
	"math"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWindowsTextBatchBuckets(t *testing.T) {
	for _, tc := range []struct{ tokens, batch, length int }{
		{2, 32, 128},
		{127, 32, 128},
		{128, 32, 128},
		{129, 16, 256},
		{256, 16, 256},
		{257, 8, 512},
		{512, 8, 512},
		{513, 4, 1024},
		{1024, 4, 1024},
		{1025, 2, 2048},
		{2048, 2, 2048},
	} {
		batch, length := windowsTextBucket(tc.tokens)
		assert.Equal(t, tc.batch, batch)
		assert.Equal(t, tc.length, length)
		assert.Equal(t, windowsBatchTokens, batch*length)
	}
}

// Bucket boundaries, partial batches and reordered lengths exercise attention
// masks, per-row pooling and output ownership across concurrent queue workers.
func TestNativeWindowsTextBatch(t *testing.T) {
	dir, library := os.Getenv("KIT_EMBED_TEST_DIR"), os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if dir == "" || library == "" {
		t.Skip("native runtime fixture is unset")
	}
	e, err := loadModel(t.Context(), dir, library)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	m := e.(*model)
	o := m.runtime.(*ort)
	if o.batchTokens() == 0 {
		t.Skip("batching GPU unavailable")
	}
	lengths := []int{31, 128, 129, 256, 257, 512, 513, 1024, 1025, 2048}
	inputs := make([][]int, len(lengths))
	want := make([][]float32, len(lengths))
	for i, length := range lengths {
		inputs[i] = m.tokenizer.encode(strings.Repeat("the ", length-2))
		require.Len(t, inputs[i], length)
		want[i], err = o.infer(t.Context(), inputs[i])
		require.NoError(t, err)
	}
	// Neither request exceeds the shared queue's 4096-token budget.
	groups := [][]int{{9, 6, 2, 0, 4}, {8, 7, 5, 3, 1}}
	var wg sync.WaitGroup
	for _, indices := range groups {
		wg.Go(func() {
			ids := make([][]int, len(indices))
			for i, index := range indices {
				ids[i] = inputs[index]
			}
			actual, err := o.inferBatch(t.Context(), ids)
			require.NoError(t, err)
			require.Len(t, actual, len(ids))
			for i, index := range indices {
				assert.GreaterOrEqual(t, batchCosine(actual[i], want[index]), .9999, "tokens %d", lengths[index])
			}
		})
	}
	wg.Wait()
	// Exercise the throughput shape as well as the B1/L128 query session.
	actual, err := o.inferBatch(t.Context(), [][]int{inputs[0], inputs[1]})
	require.NoError(t, err)
	require.Len(t, actual, 2)
	for i := range actual {
		assert.GreaterOrEqual(t, batchCosine(actual[i], want[i]), .9999)
	}
	assert.NotZero(t, o.platform.query)
	assert.Len(t, o.platform.batches, 5)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = o.inferBatch(ctx, [][]int{inputs[0]})
	assert.ErrorIs(t, err, context.Canceled)
}

func batchCosine(a, b []float32) float64 {
	var dot, left, right float64
	for i, x := range a {
		y := b[i]
		dot += float64(x) * float64(y)
		left += float64(x) * float64(x)
		right += float64(y) * float64(y)
	}
	return dot / math.Sqrt(left*right)
}
