package embedassets

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedgpu"
)

func TestPinnedGPUPacksValid(t *testing.T) {
	packs := GPUPacks()
	require.NotEmpty(t, packs)
	seenArchives := make(map[string]struct{})
	for _, p := range packs {
		t.Run(p.Name+"/"+p.GOOS+"/"+p.GOARCH, func(t *testing.T) {
			require.NoError(t, p.Validate())
			assert.Positive(t, p.TotalSize())
			for _, a := range p.Archives {
				assert.True(t, strings.HasPrefix(a.URL, "https://files.pythonhosted.org/") ||
					strings.HasPrefix(a.URL, "https://conda.anaconda.org/conda-forge/"),
					"pack archive must come from official PyPI or conda-forge: %s", a.URL)
				assert.NotContains(t, seenArchives, a.Digest, "duplicate archive digest in %s", a.Name)
				seenArchives[a.Digest] = struct{}{}
			}
		})
	}
}

func TestPacksForProbe(t *testing.T) {
	rtx5070 := embedgpu.Device{Index: 0, Name: "RTX 5070", CC: "12.0"}
	a100 := embedgpu.Device{Index: 0, Name: "A100", CC: "8.0"}
	b300 := embedgpu.Device{Index: 0, Name: "B300", CC: "10.3"}
	pascal := embedgpu.Device{Index: 0, Name: "GTX 1080", CC: "6.1"}

	for _, tc := range []struct {
		name      string
		report    embedgpu.Report
		wantPacks []string
	}{
		{
			name: "RTX bare metal Linux x64 skips CUDA pack",
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.95", CUDADriver: 13040, Devices: []embedgpu.Device{rtx5070}},
			},
			wantPacks: []string{PackTensorRTRTX},
		},
		{
			name: "RTX bare metal Windows x64 skips CUDA pack",
			report: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13000, Devices: []embedgpu.Device{rtx5070}},
			},
			wantPacks: []string{PackTensorRTRTX},
		},
		{
			name: "RTX under WSL2 selects CUDA pack",
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13040, WSL: true, Devices: []embedgpu.Device{rtx5070}},
			},
			wantPacks: []string{PackCUDA13},
		},
		{
			name: "A100 datacenter Linux arm64 selects CUDA pack",
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "arm64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.95", CUDADriver: 13040, Devices: []embedgpu.Device{a100}},
			},
			wantPacks: []string{PackCUDA13},
		},
		{
			name: "B300 datacenter Windows x64 selects CUDA pack",
			report: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13040, Devices: []embedgpu.Device{b300}},
			},
			wantPacks: []string{PackCUDA13},
		},
		{
			name: "Driver older than 580 selects no pack",
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "575.51", CUDADriver: 12090, Devices: []embedgpu.Device{rtx5070}},
			},
		},
		{
			name: "Pascal GPU selects no pack",
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13040, Devices: []embedgpu.Device{pascal}},
			},
		},
		{
			name:   "Apple silicon selects no pack",
			report: embedgpu.Report{GOOS: "darwin", GOARCH: "arm64"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := PacksForProbe(tc.report)
			var names []string
			for _, p := range got {
				names = append(names, p.Name)
			}
			assert.Equal(t, tc.wantPacks, names)
		})
	}
}

func makeSyntheticWheel(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range files {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func makeSyntheticConda(t *testing.T, pkgName string, files map[string][]byte, links map[string]string) []byte {
	t.Helper()
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	for name, data := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(data)),
			Typeflag: tar.TypeReg,
		}))
		_, err := tw.Write(data)
		require.NoError(t, err)
	}
	for name, target := range links {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     0o777,
			Typeflag: tar.TypeSymlink,
			Linkname: target,
		}))
	}
	require.NoError(t, tw.Close())

	var zstBuf bytes.Buffer
	enc, err := zstd.NewWriter(&zstBuf)
	require.NoError(t, err)
	_, err = enc.Write(tarBuf.Bytes())
	require.NoError(t, err)
	require.NoError(t, enc.Close())

	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	w, err := zw.Create("pkg-" + pkgName + ".tar.zst")
	require.NoError(t, err)
	_, err = w.Write(zstBuf.Bytes())
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return zipBuf.Bytes()
}

func TestDownloadAndExtractPackWheelAndVerify(t *testing.T) {
	wheelBytes := makeSyntheticWheel(t, map[string][]byte{
		"onnxruntime_ep_nv_tensorrt_rtx/libonnxruntime_providers_nv_tensorrt_rtx.so": []byte("plugin-elf-bytes"),
		"onnxruntime_ep_nv_tensorrt_rtx/libtensorrt_rtx.so.1.8.1":                    []byte("trt-elf-bytes"),
		"onnxruntime_ep_nv_tensorrt_rtx/__init__.py":                                 []byte("# ignored"),
	})
	digest := sha256.Sum256(wheelBytes)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(wheelBytes)
	}))
	defer server.Close()

	pack := GPUPack{
		Name:    PackTensorRTRTX,
		Kind:    PackKindORTPlugin,
		GOOS:    "linux",
		GOARCH:  "amd64",
		Library: "libonnxruntime_providers_nv_tensorrt_rtx.so",
		Archives: []Asset{{
			Name:   "plugin.whl",
			URL:    server.URL + "/plugin.whl",
			Digest: hex.EncodeToString(digest[:]),
			Size:   int64(len(wheelBytes)),
		}},
	}
	bundle := t.TempDir()
	stage := t.TempDir()
	var progress bytes.Buffer
	require.NoError(t, DownloadAndExtractPack(t.Context(), server.Client(), bundle, stage, pack, &progress))
	assert.Equal(t, len(wheelBytes), progress.Len())

	libPath, err := VerifyPack(bundle, pack)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(GPUPackDir(bundle, PackTensorRTRTX), pack.Library), libPath)
	assert.NoFileExists(t, filepath.Join(GPUPackDir(bundle, PackTensorRTRTX), "__init__.py"))

	if runtime.GOOS != "windows" {
		target, err := os.Readlink(filepath.Join(GPUPackDir(bundle, PackTensorRTRTX), "libtensorrt_rtx.so.1"))
		require.NoError(t, err)
		assert.Equal(t, "libtensorrt_rtx.so.1.8.1", target)
	}

	// Corrupting one extracted file must fail VerifyPack before use.
	require.NoError(t, os.WriteFile(libPath, []byte("tampered-elf-byt"), 0o600))
	_, err = VerifyPack(bundle, pack)
	require.ErrorIs(t, err, errPackVerification)
	installed, err := PackInstalled(bundle, pack, true)
	require.NoError(t, err)
	assert.False(t, installed)
}

func TestDownloadAndExtractPackCondaAndPartialRejection(t *testing.T) {
	condaBytes := makeSyntheticConda(t, "ort-1.32.0",
		map[string][]byte{
			"lib/libonnxruntime.so.1.32.0":         []byte("ort-cuda-binary"),
			"lib/libonnxruntime_providers_cuda.so": []byte("cuda-provider"),
			"include/onnxruntime_c_api.h":          []byte("// header ignored"),
		},
		map[string]string{
			"lib/libonnxruntime.so": "libonnxruntime.so.1.32.0",
		},
	)
	digest := sha256.Sum256(condaBytes)

	// Truncated response must never publish a partial pack into packs/<name>/.
	truncated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(condaBytes[:len(condaBytes)/2])
	}))
	defer truncated.Close()

	pack := GPUPack{
		Name:    PackCUDA13,
		Kind:    PackKindORTCore,
		GOOS:    "linux",
		GOARCH:  "amd64",
		Library: "libonnxruntime.so.1.32.0",
		Archives: []Asset{{
			Name:   "ort.conda",
			URL:    truncated.URL + "/ort.conda",
			Digest: hex.EncodeToString(digest[:]),
			Size:   int64(len(condaBytes)),
		}},
	}
	bundle := t.TempDir()
	require.Error(t, DownloadAndExtractPack(t.Context(), truncated.Client(), bundle, t.TempDir(), pack, nil))
	assert.NoDirExists(t, GPUPackDir(bundle, PackCUDA13), "partial download must not land in packs/")

	// Complete response succeeds and passes VerifyPack.
	full := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(condaBytes)
	}))
	defer full.Close()
	pack.Archives[0].URL = full.URL + "/ort.conda"
	require.NoError(t, DownloadAndExtractPack(t.Context(), full.Client(), bundle, t.TempDir(), pack, nil))
	libPath, err := VerifyPack(bundle, pack)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(GPUPackDir(bundle, PackCUDA13), pack.Library), libPath)
	assert.NoFileExists(t, filepath.Join(GPUPackDir(bundle, PackCUDA13), "onnxruntime_c_api.h"))
}

func TestDownloadAndExtractPackRepairCorruptAndOutdated(t *testing.T) {
	wheelBytes := makeSyntheticWheel(t, map[string][]byte{
		"pkg/libonnxruntime_providers_nv_tensorrt_rtx.so": []byte("plugin-elf-bytes"),
	})
	digest := sha256.Sum256(wheelBytes)
	var hits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write(wheelBytes)
	}))
	defer server.Close()

	pack := GPUPack{
		Name:    PackTensorRTRTX,
		Kind:    PackKindORTPlugin,
		GOOS:    "linux",
		GOARCH:  "amd64",
		Library: "libonnxruntime_providers_nv_tensorrt_rtx.so",
		Archives: []Asset{{
			Name:   "plugin.whl",
			URL:    server.URL + "/plugin.whl",
			Digest: hex.EncodeToString(digest[:]),
			Size:   int64(len(wheelBytes)),
		}},
	}
	bundle := t.TempDir()

	// Fresh install succeeds.
	require.NoError(t, DownloadAndExtractPack(t.Context(), server.Client(), bundle, t.TempDir(), pack, nil))
	libPath, err := VerifyPack(bundle, pack)
	require.NoError(t, err)
	assert.Equal(t, 1, hits)

	// Re-running on an already verified pack retains it without re-downloading.
	require.NoError(t, DownloadAndExtractPack(t.Context(), server.Client(), bundle, t.TempDir(), pack, nil))
	assert.Equal(t, 1, hits)

	// Corrupting the extracted library must fail VerifyPack and be repaired on re-install.
	require.NoError(t, os.WriteFile(libPath, []byte("corrupted-bytes!"), 0o600))
	_, err = VerifyPack(bundle, pack)
	require.ErrorIs(t, err, errPackVerification)

	require.NoError(t, DownloadAndExtractPack(t.Context(), server.Client(), bundle, t.TempDir(), pack, nil))
	repaired, err := VerifyPack(bundle, pack)
	require.NoError(t, err)
	assert.Equal(t, libPath, repaired)
	gotBytes, err := os.ReadFile(libPath)
	require.NoError(t, err)
	assert.Equal(t, []byte("plugin-elf-bytes"), gotBytes)
	assert.Equal(t, 2, hits)

	// Missing manifest (outdated/partial directory) must also be repaired cleanly.
	require.NoError(t, os.Remove(filepath.Join(GPUPackDir(bundle, PackTensorRTRTX), packManifestName)))
	require.NoError(t, DownloadAndExtractPack(t.Context(), server.Client(), bundle, t.TempDir(), pack, nil))
	_, err = VerifyPack(bundle, pack)
	require.NoError(t, err)
	assert.Equal(t, 3, hits)

	// If publishing a replacement fails, the previous directory is restored and
	// no backup directory is left behind.
	dest := GPUPackDir(bundle, PackTensorRTRTX)
	sentinel := filepath.Join(dest, "old-file.so")
	require.NoError(t, os.WriteFile(sentinel, []byte("prior-state"), 0o600))
	require.NoError(t, os.Remove(filepath.Join(dest, packManifestName)))
	err = publishPackDir(bundle, filepath.Join(t.TempDir(), "does-not-exist"), dest, pack)
	require.Error(t, err)
	restored, err := os.ReadFile(sentinel)
	require.NoError(t, err)
	assert.Equal(t, []byte("prior-state"), restored)
	backups, err := filepath.Glob(filepath.Join(filepath.Dir(dest), ".backup-*"))
	require.NoError(t, err)
	assert.Empty(t, backups)
}
