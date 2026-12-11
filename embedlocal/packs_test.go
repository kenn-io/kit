package embedlocal

import (
	"archive/zip"
	"bytes"
	"context"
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

func TestInstallDownloadsAndVerifiesGPUPack(t *testing.T) {
	dir := t.TempDir()
	pinned := filepath.Join(dir, "bin", embedassets.BundleTag)
	require.NoError(t, os.MkdirAll(pinned, 0o700))
	for _, name := range append(embedassets.NativeFiles(), embedassets.ExecutableName()) {
		mode := os.FileMode(0o600)
		if name == embedassets.ExecutableName() {
			mode = 0o700
		}
		require.NoError(t, os.WriteFile(filepath.Join(pinned, name), []byte("stub"), mode))
	}
	modelDir, _, err := embedassets.SelectedModel(dir, TextModel)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(modelDir, 0o700))
	modelBytes := []byte("verified-model")
	modelSum := sha256.Sum256(modelBytes)
	modelAsset := embedassets.Asset{
		Name:   "model.onnx",
		Digest: hex.EncodeToString(modelSum[:]),
		Size:   int64(len(modelBytes)),
	}
	require.NoError(t, os.WriteFile(filepath.Join(modelDir, modelAsset.Name), modelBytes, 0o600))

	libName := "libonnxruntime_providers_nv_tensorrt_rtx.so"
	if runtime.GOOS == "windows" {
		libName = "onnxruntime_providers_nv_tensorrt_rtx.dll"
	}
	var wheel bytes.Buffer
	zw := zip.NewWriter(&wheel)
	w, err := zw.Create("pkg/" + libName)
	require.NoError(t, err)
	_, err = w.Write([]byte("plugin-bytes"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	wheelBytes := wheel.Bytes()
	wheelSum := sha256.Sum256(wheelBytes)

	var hits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write(wheelBytes)
	}))
	defer server.Close()

	pack := embedassets.GPUPack{
		Name:    embedassets.PackTensorRTRTX,
		Kind:    embedassets.PackKindORTPlugin,
		GOOS:    runtime.GOOS,
		GOARCH:  runtime.GOARCH,
		Library: libName,
		Archives: []embedassets.Asset{{
			Name:   "plugin.whl",
			URL:    server.URL + "/plugin.whl",
			Digest: hex.EncodeToString(wheelSum[:]),
			Size:   int64(len(wheelBytes)),
		}},
	}
	planner := func(_ context.Context, bundle string) (packPlan, error) {
		return planPacksFromReport(bundle, embedgpu.Report{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, []embedassets.GPUPack{pack})
	}

	// Declining pack download keeps the base bundle usable without downloading.
	var confirmedSize int64
	inst, err := installWithPackPlanner(t.Context(), InstallOptions{
		DataDir: dir,
		Confirm: func(_ context.Context, size int64) (bool, error) {
			confirmedSize = size
			return false, nil
		},
	}, server.Client(), nil, []embedassets.Asset{modelAsset}, planner)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(pinned, embedassets.ExecutableName()), inst.Executable)
	assert.Equal(t, pack.TotalSize(), confirmedSize)
	assert.Equal(t, 0, hits)

	// Approving downloads, extracts, and verifies the pack.
	inst, err = installWithPackPlanner(t.Context(), InstallOptions{
		DataDir: dir,
		Confirm: func(context.Context, int64) (bool, error) { return true, nil },
	}, server.Client(), nil, []embedassets.Asset{modelAsset}, planner)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(pinned, embedassets.ExecutableName()), inst.Executable)
	assert.Equal(t, 1, hits)
	_, err = embedassets.VerifyPack(pinned, pack)
	require.NoError(t, err)

	// Second install finds the verified pack cached offline without prompting.
	_, err = installWithPackPlanner(t.Context(), InstallOptions{
		DataDir: dir,
		Confirm: func(context.Context, int64) (bool, error) {
			require.FailNow(t, "cached verified pack must not prompt")
			return false, nil
		},
	}, server.Client(), nil, []embedassets.Asset{modelAsset}, planner)
	require.NoError(t, err)
	assert.Equal(t, 1, hits)
}
