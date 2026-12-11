//go:build darwin && arm64

package embedserver

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedtest"
)

// TestNativeCoreML requires the whole graph on CoreML for every static length
// and compares it with the CPU on the same token IDs at each length boundary.
func TestNativeCoreML(t *testing.T) {
	dir, library := os.Getenv("KIT_EMBED_TEST_DIR"), os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if dir == "" || library == "" {
		t.Skip("set KIT_EMBED_TEST_DIR and KIT_EMBED_TEST_LIBRARY for native test")
	}
	cached, err := embedassets.InstalledModel(dir, embedassets.TextModel)
	require.NoError(t, err)
	tokenizer, err := loadTokenizer(filepath.Join(cached, "tokenizer.json"))
	require.NoError(t, err)
	var long []int
	for _, sample := range embedtest.Load(t, "testdata/ollama.json") {
		if sample.Tokens == 2048 {
			long = tokenizer.encode(sample.Input)
		}
	}
	require.Len(t, long, 2048)

	data := t.TempDir()
	stale := filepath.Join(data, "coreml", "stale")
	require.NoError(t, os.MkdirAll(stale, 0o700))
	model := filepath.Join(cached, "model.onnx")
	coreML, err := openCoreML(library, model, data)
	require.NoError(t, err, "CoreML must take every node")
	defer func() { require.NoError(t, coreML.Close()) }()
	assert.NoDirExists(t, stale)
	cpu, err := openORT(library, model)
	require.NoError(t, err)
	defer func() { require.NoError(t, cpu.Close()) }()

	for _, n := range []int{1, 7, 128, 129, 512, 513, 2048} {
		ids := long[:n]
		want, err := cpu.infer(t.Context(), ids)
		require.NoError(t, err)
		got, err := coreML.infer(t.Context(), ids)
		require.NoError(t, err)
		var dot, left, right, deviation float64
		for i := range want {
			x, y := float64(want[i]), float64(got[i])
			dot += x * y
			left += x * x
			right += y * y
			deviation = max(deviation, math.Abs(x-y))
		}
		cosine := dot / math.Sqrt(left*right)
		t.Logf("%d tokens: cosine %.8f, max element deviation %.3g", n, cosine, deviation)
		assert.GreaterOrEqual(t, cosine, 0.99999, "%d tokens", n)
	}
	_, err = coreML.infer(t.Context(), append(long, long[0]))
	require.ErrorContains(t, err, "exceed")
}
