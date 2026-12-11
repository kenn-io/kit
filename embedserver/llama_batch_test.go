//go:build linux || (darwin && arm64)

package embedserver

import (
	"errors"
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedtest"
)

// TestNativeGPUBatchParity runs the fixture through the server's batching
// path, from several callers at once so both llama.cpp contexts work in
// parallel, and checks every vector against Ollama and against the same input
// embedded alone.
func TestNativeGPUBatchParity(t *testing.T) {
	dir, library := os.Getenv("KIT_EMBED_TEST_DIR"), os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if dir == "" || library == "" {
		t.Skip("set KIT_EMBED_TEST_DIR and KIT_EMBED_TEST_LIBRARY for native parity")
	}
	m, err := openModels(dir, library, os.Stderr)
	require.NoError(t, err)
	local := newLocal(m)
	defer func() { require.NoError(t, local.Close()) }()
	if _, err := m.textModel(); err != nil {
		require.NoError(t, err)
	}
	if m.batchTokens() == 0 {
		if os.Getenv("KIT_EMBED_TEST_REQUIRE_GPU") != "" {
			require.Fail(t, "the text model runs without batching", m.text.runtime.placement())
		}
		t.Skip("the text model runs on the CPU, one input per call")
	}
	samples := embedtest.Load(t, "testdata/ollama.json")
	texts := make([]string, len(samples))
	for i, sample := range samples {
		texts[i] = sample.Input
	}
	alone := make([][]float32, len(samples))
	for i, sample := range samples {
		ids, err := m.tokenize(t.Context(), sample.Input)
		require.NoError(t, err)
		out, err := m.embedBatch(t.Context(), [][]int{ids})
		require.NoError(t, err)
		alone[i] = out[0]
	}
	const callers = 4
	results := make([][][]float32, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for c := range callers {
		wg.Go(func() {
			results[c], _, errs[c] = local.h.embedAll(t.Context(), texts)
		})
	}
	wg.Wait()
	worst := 1.0
	for c := range callers {
		require.NoError(t, errs[c])
		require.Len(t, results[c], len(samples))
		for i, sample := range samples {
			sample.AssertParity(t, results[c][i])
			cosine, _ := compareUnit(results[c][i], alone[i])
			worst = min(worst, cosine)
			// Batching changes GPU kernel choices, not the model; docs/kennembed.md
			// promises this bound for index compatibility.
			assert.GreaterOrEqual(t, cosine, 0.9999, "%.60s", sample.Input)
		}
	}
	t.Logf("batched against alone: minimum cosine %.7f over %d vectors", worst, callers*len(samples))
}

func TestLlamaBatchRejectsOversizedCalls(t *testing.T) {
	dir, library := os.Getenv("KIT_EMBED_TEST_DIR"), os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if dir == "" || library == "" {
		t.Skip("set KIT_EMBED_TEST_DIR and KIT_EMBED_TEST_LIBRARY for native parity")
	}
	gpu, err := openGPUText(dir, library)
	if errors.Is(err, errLlamaUnavailable) && os.Getenv("KIT_EMBED_TEST_REQUIRE_GPU") == "" {
		t.Skip(err)
	}
	require.NoError(t, err)
	defer func() { require.NoError(t, gpu.Close()) }()
	_, err = gpu.inferBatch(t.Context(), [][]int{make([]int, maxTokens), {101, 102}})
	require.ErrorContains(t, err, "at most 2048 tokens")
	_, err = gpu.inferBatch(t.Context(), make([][]int, maxBatchInputs+1))
	require.ErrorContains(t, err, "inputs per call")
}
