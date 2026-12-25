package embedlocal

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedlocal/embedassets"
)

func TestInstallDownloadsAndVerifiesGPUPack(t *testing.T) {
	dir := t.TempDir()
	pinned := filepath.Join(dir, "bin", embedassets.BundleTag)
	require.NoError(t, os.MkdirAll(pinned, 0o700))
	for _, name := range append(pinnedNativeFiles(t), embedassets.ExecutableName()) {
		mode := os.FileMode(0o600)
		if name == embedassets.ExecutableName() {
			mode = 0o700
		}
		require.NoError(t, os.WriteFile(filepath.Join(pinned, name), []byte("stub"), mode))
	}
	modelDir := testModelDir(dir)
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
		return planPacksFromList(t.Context(), bundle, []embedassets.GPUPack{pack}), nil
	}

	noPrompt, err := installWithPackPlanner(t.Context(), InstallOptions{DataDir: dir}, server.Client(), nil, []embedassets.Asset{modelAsset}, planner)
	require.NoError(t, err)
	assert.Equal(t, GPUPackResult{Name: pack.Name, Status: GPUPackNeedsApproval}, noPrompt.GPUPack)
	promptErr := errors.New("prompt unavailable")
	failed, err := installWithPackPlanner(t.Context(), InstallOptions{
		DataDir: dir,
		Confirm: func(context.Context, int64) (bool, error) { return false, promptErr },
	}, server.Client(), nil, []embedassets.Asset{modelAsset}, planner)
	require.NoError(t, err)
	assert.Equal(t, GPUPackFailed, failed.GPUPack.Status)
	require.ErrorIs(t, failed.GPUPack.Err, promptErr)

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
	assert.Equal(t, GPUPackResult{Name: pack.Name, Status: GPUPackDeclined}, inst.GPUPack)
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
	assert.Equal(t, GPUPackResult{Name: pack.Name, Status: GPUPackInstalled}, inst.GPUPack)
	_, err = embedassets.VerifyPack(pinned, pack)
	require.NoError(t, err)

	// Second install finds the verified pack cached offline without prompting.
	inst, err = installWithPackPlanner(t.Context(), InstallOptions{
		DataDir: dir,
		Confirm: func(context.Context, int64) (bool, error) {
			require.FailNow(t, "cached verified pack must not prompt")
			return false, nil
		},
	}, server.Client(), nil, []embedassets.Asset{modelAsset}, planner)
	require.NoError(t, err)
	assert.Equal(t, GPUPackResult{Name: pack.Name, Status: GPUPackCached}, inst.GPUPack)
	assert.Equal(t, 1, hits)

	// An update to another bundle version reuses the pack without a download.
	older := filepath.Join(dir, "bin", "v0.0.1")
	require.NoError(t, os.Mkdir(older, 0o700))
	require.NoError(t, os.Rename(filepath.Join(pinned, "packs"), filepath.Join(older, "packs")))
	require.NoError(t, os.WriteFile(filepath.Join(embedassets.GPUPackDir(older, pack.Name), "leftover.dll"), []byte("unverified"), 0o600))
	inst, err = installWithPackPlanner(t.Context(), InstallOptions{DataDir: dir}, server.Client(), nil, []embedassets.Asset{modelAsset}, planner)
	require.NoError(t, err)
	assert.Equal(t, GPUPackResult{Name: pack.Name, Status: GPUPackCached}, inst.GPUPack)
	assert.Equal(t, 1, hits)
	_, err = embedassets.VerifyPack(older, pack)
	require.NoError(t, err, "the older version keeps its pack")
	_, err = embedassets.VerifyPack(pinned, pack)
	require.NoError(t, err)
	assert.NoFileExists(t, filepath.Join(embedassets.GPUPackDir(pinned, pack.Name), "leftover.dll"))
}

func makePackWheelFixture(t *testing.T) (libName string, wheelBytes []byte, wheelDigest string) {
	t.Helper()
	libName = "libonnxruntime_providers_nv_tensorrt_rtx.so"
	if runtime.GOOS == "windows" {
		libName = "onnxruntime_providers_nv_tensorrt_rtx.dll"
	}
	var wheel bytes.Buffer
	zw := zip.NewWriter(&wheel)
	w, err := zw.Create("pkg/" + libName)
	require.NoError(t, err)
	_, err = w.Write(bytes.Repeat([]byte("plugin-bytes-"), 4096))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	wheelBytes = wheel.Bytes()
	sum := sha256.Sum256(wheelBytes)
	return libName, wheelBytes, hex.EncodeToString(sum[:])
}

func TestInstallUnreadableOptionalPackReusesBaseInstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX chmod 0000 permissions")
	}
	dir := t.TempDir()
	pinned := filepath.Join(dir, "bin", embedassets.BundleTag)
	require.NoError(t, os.MkdirAll(pinned, 0o700))
	for _, name := range append(pinnedNativeFiles(t), embedassets.ExecutableName()) {
		require.NoError(t, os.WriteFile(filepath.Join(pinned, name), []byte("stub"), 0o700))
	}
	modelDir := testModelDir(dir)
	require.NoError(t, os.MkdirAll(modelDir, 0o700))
	modelBytes := []byte("verified-model")
	modelSum := sha256.Sum256(modelBytes)
	modelAsset := embedassets.Asset{
		Name:   "model.onnx",
		Digest: hex.EncodeToString(modelSum[:]),
		Size:   int64(len(modelBytes)),
	}
	require.NoError(t, os.WriteFile(filepath.Join(modelDir, modelAsset.Name), modelBytes, 0o600))

	libName, wheelBytes, wheelDigest := makePackWheelFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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
			Digest: wheelDigest,
			Size:   int64(len(wheelBytes)),
		}},
	}
	require.NoError(t, embedassets.DownloadAndExtractPack(t.Context(), server.Client(), pinned, t.TempDir(), pack, nil))

	manifestPath := filepath.Join(embedassets.GPUPackDir(pinned, pack.Name), "manifest.json")
	require.NoError(t, os.Chmod(manifestPath, 0o000))
	t.Cleanup(func() { _ = os.Chmod(manifestPath, 0o600) })
	if _, readErr := os.ReadFile(manifestPath); readErr == nil {
		t.Skip("running with privileges that bypass chmod 0000")
	}

	// VerifyPack must still reject the unreadable pack before GPU use.
	_, err := embedassets.VerifyPack(pinned, pack)
	require.Error(t, err)

	planner := func(ctx context.Context, bundle string) (packPlan, error) {
		if err := ctx.Err(); err != nil {
			return packPlan{}, err
		}
		return planPacksFromList(t.Context(), bundle, []embedassets.GPUPack{pack}), nil
	}

	// With downloads disabled (Confirm == nil), the complete base installation must still be reused.
	inst, err := installWithPackPlanner(t.Context(), InstallOptions{DataDir: dir}, server.Client(), nil, []embedassets.Asset{modelAsset}, planner)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(pinned, embedassets.ExecutableName()), inst.Executable)

	// Caller cancellation must still propagate.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = installWithPackPlanner(canceled, InstallOptions{DataDir: dir}, server.Client(), nil, []embedassets.Asset{modelAsset}, planner)
	require.ErrorIs(t, err, context.Canceled)
}

func TestInstallFailedOptionalGGUFStillInstallsGPUPack(t *testing.T) {
	client, bundle, assets, _, _ := installFixture(t, "", nil)
	optional := assets[0]
	optional.Name, optional.Optional = "model.gguf", true
	optional.URL = optional.URL + ".missing"

	libName, wheelBytes, wheelDigest := makePackWheelFixture(t)
	packServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(wheelBytes)
	}))
	defer packServer.Close()

	pack := embedassets.GPUPack{
		Name:    embedassets.PackTensorRTRTX,
		Kind:    embedassets.PackKindORTPlugin,
		GOOS:    runtime.GOOS,
		GOARCH:  runtime.GOARCH,
		Library: libName,
		Archives: []embedassets.Asset{{
			Name:   "plugin.whl",
			URL:    packServer.URL + "/plugin.whl",
			Digest: wheelDigest,
			Size:   int64(len(wheelBytes)),
		}},
	}
	planner := func(_ context.Context, b string) (packPlan, error) {
		return planPacksFromList(t.Context(), b, []embedassets.GPUPack{pack}), nil
	}

	var reports [][2]int64
	dir := t.TempDir()
	inst, err := installWithPackPlanner(t.Context(), InstallOptions{
		DataDir:  dir,
		Confirm:  func(context.Context, int64) (bool, error) { return true, nil },
		Progress: func(done, total int64) { reports = append(reports, [2]int64{done, total}) },
	}, client, bundle, append(assets, optional), planner)
	require.NoError(t, err)
	_, err = embedassets.VerifyPack(filepath.Dir(inst.Executable), pack)
	require.NoError(t, err, "GPU pack must still be installed when optional GGUF download fails")
	require.NotEmpty(t, reports)
	for _, r := range reports {
		assert.LessOrEqual(t, r[0], r[1], "downloaded must never exceed total: %v", reports)
	}
	last := reports[len(reports)-1]
	assert.Equal(t, last[0], last[1], "final progress must end complete: %v", reports)
}

func TestInstallProgressCountsAndDropsGPUPackBytes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		packFails bool
		decline   bool
	}{
		{name: "fresh install with approved pack"},
		{name: "fresh install with declined pack", decline: true},
		{name: "fresh install with failed pack", packFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, bundle, assets, _, _ := installFixture(t, "", nil)
			libName, wheelBytes, wheelDigest := makePackWheelFixture(t)
			packServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.packFails {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_, _ = w.Write(wheelBytes)
			}))
			defer packServer.Close()

			pack := embedassets.GPUPack{
				Name:    embedassets.PackTensorRTRTX,
				Kind:    embedassets.PackKindORTPlugin,
				GOOS:    runtime.GOOS,
				GOARCH:  runtime.GOARCH,
				Library: libName,
				Archives: []embedassets.Asset{{
					Name:   "plugin.whl",
					URL:    packServer.URL + "/plugin.whl",
					Digest: wheelDigest,
					Size:   int64(len(wheelBytes)),
				}},
			}
			planner := func(_ context.Context, b string) (packPlan, error) {
				return planPacksFromList(t.Context(), b, []embedassets.GPUPack{pack}), nil
			}

			var confirms []int64
			var reports [][2]int64
			dir := t.TempDir()
			inst, err := installWithPackPlanner(t.Context(), InstallOptions{
				DataDir: dir,
				Confirm: func(_ context.Context, size int64) (bool, error) {
					confirms = append(confirms, size)
					return len(confirms) == 1 || !tc.decline, nil
				},
				Progress: func(done, total int64) {
					reports = append(reports, [2]int64{done, total})
				},
			}, client, bundle, assets, planner)
			require.NoError(t, err)
			require.Len(t, confirms, 2, "fresh install must confirm base assets first and GPU packs second")
			assert.Equal(t, pack.TotalSize(), confirms[1])

			require.NotEmpty(t, reports)
			baseTotal := reports[0][1]
			if tc.decline {
				assert.Equal(t, GPUPackResult{Name: pack.Name, Status: GPUPackDeclined}, inst.GPUPack)
				assert.Equal(t, [2]int64{baseTotal, baseTotal}, reports[len(reports)-1])
				assert.NoDirExists(t, embedassets.GPUPackDir(filepath.Dir(inst.Executable), pack.Name))
				return
			}
			sawIncreasedTotal := false
			for _, r := range reports {
				assert.LessOrEqual(t, r[0], r[1], "downloaded must never exceed total: %v", reports)
				if r[1] == baseTotal+pack.TotalSize() {
					sawIncreasedTotal = true
				}
			}
			assert.True(t, sawIncreasedTotal, "progress total must include approved pack bytes before pack download starts: %v", reports)

			last := reports[len(reports)-1]
			assert.Equal(t, last[0], last[1], "successful install must end with downloaded == total: %v", reports)
			if tc.packFails {
				assert.Equal(t, GPUPackFailed, inst.GPUPack.Status)
				require.Error(t, inst.GPUPack.Err)
				assert.Equal(t, baseTotal, last[1], "failed pack bytes must be dropped from total")
				_, verifyErr := embedassets.VerifyPack(filepath.Dir(inst.Executable), pack)
				require.Error(t, verifyErr)
			} else {
				assert.Equal(t, GPUPackResult{Name: pack.Name, Status: GPUPackInstalled}, inst.GPUPack)
				assert.Equal(t, baseTotal+pack.TotalSize(), last[1])
				_, verifyErr := embedassets.VerifyPack(filepath.Dir(inst.Executable), pack)
				require.NoError(t, verifyErr)
			}
		})
	}
}

func TestInstallFallbackWhenBundleLacksProbeGPU(t *testing.T) {
	// installFixture writes a non-binary stub executable, so --probe-gpu fails
	// just like an older pinned bundle that lacks the flag.
	client, bundle, assets, _, _ := installFixture(t, "", nil)
	dir := t.TempDir()
	inst, err := install(t.Context(), InstallOptions{
		DataDir: dir,
		Confirm: func(context.Context, int64) (bool, error) { return true, nil },
	}, client, bundle, assets)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "bin", embedassets.BundleTag, embedassets.ExecutableName()), inst.Executable)
	assert.Equal(t, GPUPackFailed, inst.GPUPack.Status)
	require.ErrorContains(t, inst.GPUPack.Err, "probe GPU")
}

func TestInstallSkipGPUPacks(t *testing.T) {
	libName, wheelBytes, wheelDigest := makePackWheelFixture(t)
	newPack := func(t *testing.T) (embedassets.GPUPack, *http.Client, *int, func(context.Context, string) (packPlan, error)) {
		t.Helper()
		var hits int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits++
			_, _ = w.Write(wheelBytes)
		}))
		t.Cleanup(server.Close)
		pack := embedassets.GPUPack{
			Name:    embedassets.PackTensorRTRTX,
			Kind:    embedassets.PackKindORTPlugin,
			GOOS:    runtime.GOOS,
			GOARCH:  runtime.GOARCH,
			Library: libName,
			Archives: []embedassets.Asset{{
				Name:   "plugin.whl",
				URL:    server.URL + "/plugin.whl",
				Digest: wheelDigest,
				Size:   int64(len(wheelBytes)),
			}},
		}
		planner := func(_ context.Context, bundle string) (packPlan, error) {
			return planPacksFromList(t.Context(), bundle, []embedassets.GPUPack{pack}), nil
		}
		return pack, server.Client(), &hits, planner
	}

	t.Run("ready bundle with missing model skips pack", func(t *testing.T) {
		client, _, assets, _, _ := installFixture(t, "", nil)
		var modelBytes int64
		for _, a := range assets {
			modelBytes += a.Size
		}
		dir := t.TempDir()
		pinned := filepath.Join(dir, "bin", embedassets.BundleTag)
		require.NoError(t, os.MkdirAll(pinned, 0o700))
		for _, name := range append(pinnedNativeFiles(t), embedassets.ExecutableName()) {
			mode := os.FileMode(0o600)
			if name == embedassets.ExecutableName() {
				mode = 0o700
			}
			require.NoError(t, os.WriteFile(filepath.Join(pinned, name), []byte("stub"), mode))
		}
		pack, _, packHits, planner := newPack(t)

		var confirms []int64
		inst, err := installWithPackPlanner(t.Context(), InstallOptions{
			DataDir:      dir,
			SkipGPUPacks: true,
			Confirm: func(_ context.Context, size int64) (bool, error) {
				confirms = append(confirms, size)
				return true, nil
			},
		}, client, nil, assets, planner)
		require.NoError(t, err)
		assert.Equal(t, []int64{modelBytes}, confirms)
		assert.Equal(t, 0, *packHits)
		assert.Equal(t, GPUPackResult{Name: pack.Name, Status: GPUPackDeclined}, inst.GPUPack)
		missing, err := embedassets.MissingModel(testModelDir(dir), assets, true)
		require.NoError(t, err)
		assert.Empty(t, missing)
	})

	t.Run("fresh install skips pack", func(t *testing.T) {
		client, bundle, assets, _, _ := installFixture(t, "", nil)
		var modelBytes int64
		for _, a := range assets {
			modelBytes += a.Size
		}
		pack, _, packHits, planner := newPack(t)

		var confirms []int64
		dir := t.TempDir()
		inst, err := installWithPackPlanner(t.Context(), InstallOptions{
			DataDir:      dir,
			SkipGPUPacks: true,
			Confirm: func(_ context.Context, size int64) (bool, error) {
				confirms = append(confirms, size)
				return true, nil
			},
		}, client, bundle, assets, planner)
		require.NoError(t, err)
		assert.Equal(t, []int64{bundleSize(t, bundle) + modelBytes}, confirms)
		assert.Equal(t, 0, *packHits)
		assert.Equal(t, GPUPackResult{Name: pack.Name, Status: GPUPackDeclined}, inst.GPUPack)
		assert.NoDirExists(t, embedassets.GPUPackDir(filepath.Dir(inst.Executable), pack.Name))
	})

	t.Run("already installed pack stays cached", func(t *testing.T) {
		dir := t.TempDir()
		pinned := filepath.Join(dir, "bin", embedassets.BundleTag)
		require.NoError(t, os.MkdirAll(pinned, 0o700))
		for _, name := range append(pinnedNativeFiles(t), embedassets.ExecutableName()) {
			mode := os.FileMode(0o600)
			if name == embedassets.ExecutableName() {
				mode = 0o700
			}
			require.NoError(t, os.WriteFile(filepath.Join(pinned, name), []byte("stub"), mode))
		}
		modelDir := testModelDir(dir)
		require.NoError(t, os.MkdirAll(modelDir, 0o700))
		modelBytes := []byte("verified-model")
		modelSum := sha256.Sum256(modelBytes)
		modelAsset := embedassets.Asset{
			Name:   "model.onnx",
			Digest: hex.EncodeToString(modelSum[:]),
			Size:   int64(len(modelBytes)),
		}
		require.NoError(t, os.WriteFile(filepath.Join(modelDir, modelAsset.Name), modelBytes, 0o600))

		pack, packClient, packHits, planner := newPack(t)
		require.NoError(t, embedassets.DownloadAndExtractPack(t.Context(), packClient, pinned, t.TempDir(), pack, nil))
		*packHits = 0

		inst, err := installWithPackPlanner(t.Context(), InstallOptions{
			DataDir:      dir,
			SkipGPUPacks: true,
			Confirm: func(context.Context, int64) (bool, error) {
				require.FailNow(t, "cached install must not prompt")
				return false, nil
			},
		}, packClient, nil, []embedassets.Asset{modelAsset}, planner)
		require.NoError(t, err)
		assert.Equal(t, 0, *packHits)
		assert.Equal(t, GPUPackResult{Name: pack.Name, Status: GPUPackCached}, inst.GPUPack)
	})
}
