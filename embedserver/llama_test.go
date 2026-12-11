//go:build linux || (darwin && arm64)

package embedserver

import (
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedtest"
)

func TestLlamaABIAssumptions(t *testing.T) {
	assert.Equal(t, uintptr(llamaModelParamsSize), unsafe.Sizeof(llamaModelParams{}))
	assert.Equal(t, uintptr(llamaContextParamsSize), unsafe.Sizeof(llamaContextParams{}))

	var b llamaBatch
	assert.Equal(t, uintptr(56), unsafe.Sizeof(b))
	assert.Equal(t, uintptr(0), unsafe.Offsetof(b.tokenCount))
	assert.Equal(t, uintptr(8), unsafe.Offsetof(b.token))
	assert.Equal(t, uintptr(24), unsafe.Offsetof(b.position))
	assert.Equal(t, uintptr(32), unsafe.Offsetof(b.seqCount))
	assert.Equal(t, uintptr(40), unsafe.Offsetof(b.seqID))
	assert.Equal(t, uintptr(48), unsafe.Offsetof(b.outputs))

	var o llamaTensorOverride
	assert.Equal(t, uintptr(16), unsafe.Sizeof(o))
	assert.Equal(t, uintptr(0), unsafe.Offsetof(o.pattern))
	assert.Equal(t, uintptr(8), unsafe.Offsetof(o.buffer))
}

func TestLlamaContextPrepareBatch(t *testing.T) {
	c := newLlamaContext(0)
	defer c.pinner.Unpin()
	batch := c.prepareBatch([][]int{{101, 200, 102}, {101, 300}})
	require.Equal(t, int32(5), batch.tokenCount)
	assert.Equal(t, []int32{101, 200, 102, 101, 300}, unsafe.Slice(batch.token, 5))
	assert.Equal(t, []int32{0, 1, 2, 0, 1}, unsafe.Slice(batch.position, 5))
	assert.Equal(t, []int32{1, 1, 1, 1, 1}, unsafe.Slice(batch.seqCount, 5))
	assert.Equal(t, []int8{1, 1, 1, 1, 1}, unsafe.Slice(batch.outputs, 5))
	seqPtrs := unsafe.Slice(batch.seqID, 5)
	seqIDs := make([]int32, 5)
	for i, ptr := range seqPtrs {
		require.NotNil(t, ptr)
		seqIDs[i] = *ptr
	}
	assert.Equal(t, []int32{0, 0, 0, 1, 1}, seqIDs)
}

func BenchmarkLlamaContextPrepareBatch(b *testing.B) {
	for _, tc := range []struct {
		name      string
		seqs, len int
	}{
		{"32x32", 32, 32},
		{"64x16", 64, 16},
		{"1x1024", 1, 1024},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ids := inputs(1, tc.seqs, tc.len)
			c := newLlamaContext(0)
			defer c.pinner.Unpin()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				batch := c.prepareBatch(ids)
				if batch.tokenCount == 0 {
					require.Fail(b, "empty batch")
				}
			}
		})
	}
}

func TestLlamaInferBatchHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c := newLlamaContext(1)
	defer c.pinner.Unpin()
	idle := make(chan *llamaContext, 1)
	idle <- c
	text := &llamaText{
		api: &llamaAPI{
			encode: func(uintptr, llamaBatch) int32 {
				assert.Fail(t, "encode must not run for a canceled context")
				return 0
			},
		},
		idle: idle,
	}
	for range 32 {
		_, err := text.inferBatch(ctx, [][]int{{101, 102}})
		require.ErrorIs(t, err, context.Canceled)
	}
}

func TestLlamaLog(t *testing.T) {
	var api llamaAPI
	send := func(level uintptr, msg string) {
		raw := append([]byte(msg), 0)
		api.log(level, &raw[0], 0)
	}
	// Non-warning levels and nil text are ignored.
	send(2, "info message\n")
	api.log(ggmlLogError, nil, 0)
	assert.Empty(t, api.lastLog())

	// C passes enum ggml_log_level as a 32-bit int; AAPCS64 leaves upper
	// register bits unspecified. Whitespace-only chunks (common from llama.cpp)
	// must not consume ring slots or leave empty segments in lastLog.
	const dirtyUpper = uintptr(0xdeadbeef) << 32
	send(dirtyUpper|ggmlLogWarn, "first warning\n")
	send(ggmlLogWarn, "   \n")
	send(dirtyUpper|ggmlLogError, "  second error  \n")
	assert.Equal(t, "first warning; second error", api.lastLog())

	// Ring keeps the 8 newest non-empty entries, oldest first.
	for i := range 8 {
		send(ggmlLogWarn, string(rune('a'+i)))
	}
	assert.Equal(t, "a; b; c; d; e; f; g; h", api.lastLog())
}

func TestLlamaClosesHandleOnMissingSymbols(t *testing.T) {
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("C compiler required for the runtime fixture")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "unloaded")
	t.Setenv("KIT_LLAMA_TEST_UNLOADED", marker)
	source := filepath.Join(dir, "stub.c")
	library := filepath.Join(dir, llamaLibrary)
	require.NoError(t, os.WriteFile(source, []byte(`
#include <stdio.h>
#include <stdlib.h>

__attribute__((destructor))
static void on_unload(void) {
    const char *path = getenv("KIT_LLAMA_TEST_UNLOADED");
    if (path != NULL) {
        FILE *f = fopen(path, "w");
        if (f != NULL) fclose(f);
    }
}
`), 0o600))
	output, err := exec.CommandContext(t.Context(), compiler, "-shared", "-fPIC", "-o", library, source).CombinedOutput()
	require.NoError(t, err, "%s", output)
	_, err = openLlamaAPI(dir)
	require.ErrorContains(t, err, "load llama.cpp")
	assert.FileExists(t, marker, "failed symbol lookup must close the library handle")
}

func TestLlamaRetriesFailedLoad(t *testing.T) {
	llamaMu.Lock()
	loaded := llamaLoaded
	llamaMu.Unlock()
	_, err := loadLlama(t.TempDir())
	require.ErrorIs(t, err, errLlamaUnavailable)
	library := os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if library == "" || loaded != nil {
		t.Skip("needs KIT_EMBED_TEST_LIBRARY and a process that has not loaded llama.cpp")
	}
	// A CPU-only runtime directory without llama.cpp is a supported fixture.
	if _, err := os.Stat(filepath.Join(filepath.Dir(library), llamaLibrary)); err != nil {
		t.Skip(err)
	}
	api, err := loadLlama(filepath.Dir(library))
	require.NoError(t, err, "a failed load must not block a later bundle")
	assert.Equal(t, filepath.Dir(library), api.dir)
}

func nativeTextFixture(t *testing.T) (dir, library string) {
	t.Helper()
	dir, library = os.Getenv("KIT_EMBED_TEST_DIR"), os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if dir == "" || library == "" {
		t.Skip("set KIT_EMBED_TEST_DIR and KIT_EMBED_TEST_LIBRARY for native parity")
	}
	return dir, library
}

func openNativeGPUText(t *testing.T, dir, library string) *llamaText {
	t.Helper()
	gpu, err := openGPUText(dir, library)
	// Skip hosts without a GPU or the GGUF model; fail anything else.
	if errors.Is(err, errLlamaUnavailable) && os.Getenv("KIT_EMBED_TEST_REQUIRE_GPU") == "" {
		t.Skip(err)
	}
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, gpu.Close()) })
	return gpu
}

// TestNativeGPUParity compares llama.cpp on the GPU with ONNX Runtime on the
// CPU and with Ollama. It skips where llama.cpp finds no GPU; set
// KIT_EMBED_TEST_REQUIRE_GPU to fail instead.
func TestNativeGPUParity(t *testing.T) {
	dir, library := nativeTextFixture(t)
	cached, err := embedassets.InstalledModel(dir, embedassets.TextModel)
	require.NoError(t, err)
	tokens, err := loadTokenizer(filepath.Join(cached, "tokenizer.json"))
	require.NoError(t, err)
	gpu := openNativeGPUText(t, dir, library)
	t.Log("nomic-embed-text runs on " + gpu.placement())
	cpu, err := openCPUText(cached, library, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, cpu.Close()) }()
	worst, deviation := 1.0, 0.0
	for _, sample := range embedtest.Load(t, "testdata/ollama.json") {
		ids := tokens.encode(sample.Input)
		left, err := gpu.infer(t.Context(), ids)
		require.NoError(t, err)
		right, err := cpu.infer(t.Context(), ids)
		require.NoError(t, err)
		sample.AssertParity(t, left)
		cosine, difference := compareUnit(left, right)
		worst, deviation = min(worst, cosine), max(deviation, difference)
		// docs/kennembed.md promises this bound for index compatibility.
		assert.GreaterOrEqual(t, cosine, 0.9999, "%.60s", sample.Input)
	}
	t.Logf("GPU against CPU: minimum cosine %.7f, maximum normalized component difference %.6f", worst, deviation)
}

// compareUnit returns the cosine similarity of a and b and the largest
// component difference after L2 normalization.
func compareUnit(a, b []float32) (float64, float64) {
	var dot, left, right float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		left += float64(a[i]) * float64(a[i])
		right += float64(b[i]) * float64(b[i])
	}
	left, right = math.Sqrt(left), math.Sqrt(right)
	var difference float64
	for i := range a {
		difference = max(difference, math.Abs(float64(a[i])/left-float64(b[i])/right))
	}
	return dot / (left * right), difference
}
