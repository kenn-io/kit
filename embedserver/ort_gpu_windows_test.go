package embedserver

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedassets"
)

func TestWindowsSessionSelection(t *testing.T) {
	failed := errors.New("GPU initialization failed")
	for _, tc := range []struct {
		name       string
		adapters   []directMLAdapter
		discovery  error
		failures   map[int]error
		cpuFailure error
		wantCalls  []int
		wantLog    string
		wantError  error
	}{
		{
			name:      "preferred GPU succeeds",
			adapters:  []directMLAdapter{{2, "discrete"}, {0, "integrated"}},
			wantCalls: []int{2}, wantLog: "DmlExecutionProvider (discrete)",
		},
		{
			name:      "try remaining hardware before CPU",
			adapters:  []directMLAdapter{{2, "discrete"}, {0, "integrated"}},
			failures:  map[int]error{2: failed},
			wantCalls: []int{2, 0}, wantLog: "DmlExecutionProvider (integrated)",
		},
		{
			name:     "all GPUs fail",
			adapters: []directMLAdapter{{1, "first"}, {0, "second"}},
			failures: map[int]error{1: failed, 0: failed}, wantCalls: []int{1, 0, -1},
			wantLog: "CPUExecutionProvider; GPU unavailable: first: GPU initialization failed second: GPU initialization failed",
		},
		{
			name:      "no hardware adapters",
			discovery: errors.New("no hardware GPU adapters"), wantCalls: []int{-1},
			wantLog: "CPUExecutionProvider; GPU unavailable: no hardware GPU adapters",
		},
		{
			name:      "enumeration failure is explained",
			discovery: errors.New("DXGI unavailable"), wantCalls: []int{-1},
			wantLog: "CPUExecutionProvider; GPU unavailable: DXGI unavailable",
		},
		{
			name:     "CPU failure is not hidden",
			adapters: []directMLAdapter{{0, "GPU"}}, failures: map[int]error{0: failed},
			cpuFailure: errors.New("bad model"), wantCalls: []int{0, -1}, wantError: failed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []int
			provider, err := selectWindowsSession(tc.adapters, tc.discovery, func(adapter *directMLAdapter) error {
				if adapter == nil {
					calls = append(calls, -1)
					return tc.cpuFailure
				}
				calls = append(calls, adapter.index)
				return tc.failures[adapter.index]
			})
			if tc.wantError != nil {
				require.ErrorIs(t, err, tc.wantError)
				require.ErrorIs(t, err, tc.cpuFailure)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantCalls, calls)
			assert.Equal(t, tc.wantLog, provider)
		})
	}
}

func TestDirectMLTextLength(t *testing.T) {
	for _, tc := range []struct{ length, bucket int }{
		{2, 32},
		{31, 32},
		{32, 32},
		{33, 64},
		{64, 64},
		{65, 128},
		{127, 128},
		{128, 128},
		{129, 256},
		{2047, 2048},
		{2048, 2048},
		{2049, 4096},
		{4096, 4096},
		{4097, 8192},
		{8192, 8192},
	} {
		assert.Equal(t, tc.bucket, directMLTextLength(tc.length), "length %d", tc.length)
	}
}

// Exercise the real padded graph at bucket boundaries against the same
// runtime's CPU provider. The ordinary suite needs no native files or GPU.
func TestNativeWindowsPaddingParity(t *testing.T) {
	dir, library := os.Getenv("KIT_EMBED_TEST_DIR"), os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if dir == "" || library == "" {
		t.Skip("native runtime fixture is unset")
	}
	e, err := loadModel(t.Context(), dir, library)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	m := e.(*model)
	if m.ort.platform.options == 0 {
		t.Skip("DirectML hardware is unavailable")
	}
	// Borrow the environment/allocator; own only this reference CPU session.
	// Cleanup ordering releases it before the model unloads the native library.
	cpu := *m.ort
	cpu.platform, cpu.session = ortPlatform{}, 0
	var options uintptr
	require.NoError(t, cpu.check(cpu.createOptions(&options)))
	defer cpu.releaseOptions(options)
	require.NoError(t, cpu.check(cpu.setOptimization(options, 1)))
	path, err := modelPath(filepath.Join(embedassets.ModelDir(dir), "model.onnx"))
	require.NoError(t, err)
	var pin runtime.Pinner
	pin.Pin(path)
	defer pin.Unpin()
	require.NoError(t, cpu.check(cpu.createSession(cpu.env, path, options, &cpu.session)))
	t.Cleanup(func() { cpu.releaseSession(cpu.session) })
	for _, length := range []int{31, 32, 33, 127, 128, 129, 2047, 2048} {
		ids := m.tokenizer.encode(strings.Repeat("the ", length-2))
		require.Len(t, ids, length)
		actual, err := m.ort.infer(t.Context(), ids)
		require.NoError(t, err)
		expected, err := cpu.infer(t.Context(), ids)
		require.NoError(t, err)
		actual, expected = normalizeDimensions(actual, 768), normalizeDimensions(expected, 768)
		var dot, left, right, deviation float64
		for i, value := range actual {
			x, y := float64(value), float64(expected[i])
			dot += x * y
			left += x * x
			right += y * y
			deviation = max(deviation, math.Abs(x-y))
		}
		cosine := dot / math.Sqrt(left*right)
		t.Logf("tokens=%d padded=%d cosine=%.9f max_deviation=%.9f", length, directMLTextLength(length), cosine, deviation)
		assert.GreaterOrEqual(t, cosine, .999, "tokens %d", length)
		assert.Less(t, deviation, .002, "tokens %d", length)
		assert.LessOrEqual(t, len(m.ort.platform.text), 2)
		cached := m.ort.platform.text[len(m.ort.platform.text)-1]
		gpu, cpu, err := m.ort.assignmentCounts(m.ort.platform.table, cached.session)
		require.NoError(t, err)
		assert.Positive(t, gpu)
		assert.Zero(t, cpu)
	}
}
