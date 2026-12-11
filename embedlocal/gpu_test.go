package embedlocal

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedgpu"
)

func TestInstallGPUPack(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows ZIP pack")
	}
	data := []byte("native runtime fixture")
	hash := sha256.Sum256(data)
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	entry, err := writer.Create("onnxruntime_conda.dll")
	require.NoError(t, err)
	_, err = entry.Write(data)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	archiveHash := sha256.Sum256(archive.Bytes())
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, err := w.Write(archive.Bytes())
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	pack := embedassets.GPUPack{
		Name: "nvidia-cuda12", GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Library: "onnxruntime_conda.dll", APIVersion: 22,
		Asset: embedassets.Asset{Name: "runtime.zip", URL: server.URL, Digest: hex.EncodeToString(archiveHash[:]), Size: int64(archive.Len())},
		Files: []embedassets.Asset{{Name: "onnxruntime_conda.dll", Digest: hex.EncodeToString(hash[:]), Size: int64(len(data))}},
	}
	bundle := t.TempDir()
	probe := embedgpu.Report{Schema: 1, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, NVIDIA: embedgpu.NVIDIA{CUDADriver: 12090, Devices: []embedgpu.Device{{CC: "8.0"}}}}
	manifest := embedassets.GPUPackManifest{Schema: 1, Packs: []embedassets.GPUPack{pack}}
	plan, err := planGPUReport(bundle, manifest, probe)
	require.NoError(t, err)
	assert.Equal(t, int64(archive.Len()), plan.bytes)
	require.NoError(t, installGPU(t.Context(), server.Client(), bundle, t.TempDir(), plan, nil))
	assert.Equal(t, 1, requests)
	selection, err := embedassets.ReadGPUSelection(bundle)
	require.NoError(t, err)
	assert.Equal(t, []embedassets.GPUPack{pack}, selection.Packs)
	plan, err = planGPUReport(bundle, manifest, probe)
	require.NoError(t, err)
	assert.Empty(t, plan.missing)
	require.NoError(t, os.WriteFile(filepath.Join(embedassets.GPUPackDir(bundle, pack.Name), pack.Library), bytes.Repeat([]byte{'x'}, len(data)), 0o600))
	plan, err = planGPUReport(bundle, manifest, probe)
	require.NoError(t, err)
	assert.Len(t, plan.missing, 1, "same-size corruption must be repaired")
}
