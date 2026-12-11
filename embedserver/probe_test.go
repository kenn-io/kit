package embedserver

import (
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedgpu"
)

func TestOpenModelsContextHonorsCancellation(t *testing.T) {
	library := filepath.Join(t.TempDir(), "libonnxruntime.so")
	require.NoError(t, os.WriteFile(library, []byte("stub"), 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := openModelsContext(ctx, t.TempDir(), library, nil)
	require.ErrorIs(t, err, context.Canceled)
}

func TestOpenModelsWithPrecomputedProbe(t *testing.T) {
	library := filepath.Join(t.TempDir(), "libonnxruntime.so")
	require.NoError(t, os.WriteFile(library, []byte("stub"), 0o600))
	precomputed := embedgpu.Report{
		Schema: embedgpu.Schema,
		GOOS:   "linux",
		GOARCH: "amd64",
		NVIDIA: embedgpu.NVIDIA{
			Driver:     "580.95.05",
			CUDADriver: 13040,
			Devices:    []embedgpu.Device{{Index: 0, Name: "RTX 5070", CC: "12.0"}},
		},
	}
	m, err := openModelsWithProbe(t.Context(), t.TempDir(), library, precomputed, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, m.Close()) }()
	assert.Equal(t, precomputed, m.env.probe)
}

func TestRunProbeSubprocess(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	helperArgs := func(mode string) []string {
		return []string{"-test.run=^TestProbeSubprocessHelper$", "--", mode}
	}

	t.Run("valid report", func(t *testing.T) {
		report, err := runProbeSubprocess(t.Context(), exe, helperArgs("valid"), 5*time.Second)
		require.NoError(t, err)
		assert.Equal(t, embedgpu.Schema, report.Schema)
		assert.Equal(t, runtime.GOOS, report.GOOS)
		assert.Equal(t, runtime.GOARCH, report.GOARCH)
		assert.Equal(t, "580.95.05", report.NVIDIA.Driver)
		assert.Equal(t, 13040, report.NVIDIA.CUDADriver)
		require.Len(t, report.NVIDIA.Devices, 1)
		assert.Equal(t, "RTX 5070", report.NVIDIA.Devices[0].Name)
	})

	t.Run("timeout degrades to no NVIDIA acceleration", func(t *testing.T) {
		start := time.Now()
		report, err := runProbeSubprocess(t.Context(), exe, helperArgs("hang"), 100*time.Millisecond)
		require.NoError(t, err)
		assert.Less(t, time.Since(start), 3*time.Second)
		assert.Equal(t, runtime.GOOS, report.GOOS)
		assert.Equal(t, runtime.GOARCH, report.GOARCH)
		assert.Empty(t, report.NVIDIA.Devices)
		assert.NotEmpty(t, report.NVIDIA.Error)
		assert.False(t, matchTensorRTRTX(report))
		assert.False(t, matchCUDA(report))
	})

	t.Run("caller cancellation aborts probe", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(100 * time.Millisecond)
			cancel()
		}()
		start := time.Now()
		_, err := runProbeSubprocess(ctx, exe, helperArgs("hang"), 10*time.Second)
		require.ErrorIs(t, err, context.Canceled)
		assert.Less(t, time.Since(start), 3*time.Second)
	})

	for _, mode := range []string{"exit-fail", "bad-json", "wrong-schema"} {
		t.Run(mode+" degrades cleanly", func(t *testing.T) {
			report, err := runProbeSubprocess(t.Context(), exe, helperArgs(mode), 5*time.Second)
			require.NoError(t, err)
			assert.Equal(t, runtime.GOOS, report.GOOS)
			assert.Equal(t, runtime.GOARCH, report.GOARCH)
			assert.NotNil(t, report.NVIDIA.Devices)
			assert.Empty(t, report.NVIDIA.Devices)
			assert.NotEmpty(t, report.NVIDIA.Error)
			assert.False(t, matchTensorRTRTX(report))
			assert.False(t, matchCUDA(report))
		})
	}
}

func TestProbeSubprocessHelper(t *testing.T) {
	if len(os.Args) < 3 || os.Args[len(os.Args)-2] != "--" {
		return
	}
	switch os.Args[len(os.Args)-1] {
	case "valid":
		report := embedgpu.Report{
			Schema: embedgpu.Schema,
			GOOS:   runtime.GOOS,
			GOARCH: runtime.GOARCH,
			NVIDIA: embedgpu.NVIDIA{
				Driver:     "580.95.05",
				CUDADriver: 13040,
				Devices:    []embedgpu.Device{{Index: 0, Name: "RTX 5070", CC: "12.0"}},
			},
		}
		require.NoError(t, json.MarshalWrite(os.Stdout, report))
		os.Exit(0)
	case "hang":
		// Wait until killed by the parent's probe timeout or cancellation.
		select {}
	case "exit-fail":
		os.Exit(2)
	case "bad-json":
		_, _ = os.Stdout.WriteString("{not-json")
		os.Exit(0)
	case "wrong-schema":
		require.NoError(t, json.MarshalWrite(os.Stdout, embedgpu.Report{Schema: 999, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}))
		os.Exit(0)
	}
}
