package embedassets

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedlocal/embedgpu"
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
					strings.HasPrefix(a.URL, llamaURLBase),
					"pack archive must come from official PyPI or pinned llama.cpp release: %s", a.URL)
				assert.NotContains(t, seenArchives, a.Digest, "duplicate archive digest in %s", a.Name)
				seenArchives[a.Digest] = struct{}{}
			}
		})
	}
}

func TestPacksForProbeAndModel(t *testing.T) {
	rtx5070 := embedgpu.Device{Index: 0, Name: "RTX 5070", CC: "12.0"}
	rtx4090 := embedgpu.Device{Index: 0, Name: "RTX 4090", CC: "8.9"}
	rtx2080 := embedgpu.Device{Index: 0, Name: "RTX 2080", CC: "7.5"}
	a100 := embedgpu.Device{Index: 0, Name: "A100", CC: "8.0"}
	gh200 := embedgpu.Device{Index: 0, Name: "GH200", CC: "9.0"}
	b200 := embedgpu.Device{Index: 0, Name: "B200", CC: "10.0"}
	b300 := embedgpu.Device{Index: 0, Name: "B300", CC: "10.3"}
	gb10 := embedgpu.Device{Index: 0, Name: "GB10", CC: "12.1"}
	tccA100 := embedgpu.Device{Index: 0, Name: "A100", CC: "8.0", TCC: true}
	tccRTX5070 := embedgpu.Device{Index: 0, Name: "RTX 5070", CC: "12.0", TCC: true}
	pascal := embedgpu.Device{Index: 0, Name: "GTX 1080", CC: "6.1"}

	for _, tc := range []struct {
		name      string
		model     string
		report    embedgpu.Report
		wantPacks []string
	}{
		{
			name: "RTX bare metal Linux x64 probe selects llama-cuda and TensorRT RTX",
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.95", CUDADriver: 13040, Devices: []embedgpu.Device{rtx5070}},
			},
			wantPacks: []string{PackLlamaCUDA, PackTensorRTRTX},
		},
		{
			name:  "tiny OCR needs no GPU pack",
			model: TinyOCRModel,
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.95", CUDADriver: 13040, Devices: []embedgpu.Device{rtx5070}},
			},
		},
		{
			name:  "RTX bare metal Linux x64 text model selects llama-cuda",
			model: TextModel,
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.95", CUDADriver: 13040, Devices: []embedgpu.Device{rtx5070}},
			},
			wantPacks: []string{PackLlamaCUDA},
		},
		{
			name:  "RTX bare metal Linux x64 face model selects TensorRT RTX",
			model: FaceModel,
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.95", CUDADriver: 13040, Devices: []embedgpu.Device{rtx5070}},
			},
			wantPacks: []string{PackTensorRTRTX},
		},
		{
			name: "RTX bare metal Windows x64 probe selects llama-cuda and TensorRT RTX",
			report: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13000, Devices: []embedgpu.Device{rtx5070}},
			},
			wantPacks: []string{PackLlamaCUDA, PackTensorRTRTX},
		},
		{
			name:  "RTX bare metal Windows x64 text model selects llama-cuda",
			model: TextModel,
			report: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13000, Devices: []embedgpu.Device{rtx5070}},
			},
			wantPacks: []string{PackLlamaCUDA},
		},
		{
			name: "RTX under WSL2 selects llama-cuda with driver 580",
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13040, WSL: true, Devices: []embedgpu.Device{rtx5070}},
			},
			wantPacks: []string{PackLlamaCUDA},
		},
		{
			name:  "WSL2 face model skips text-only llama-cuda pack",
			model: FaceModel,
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13040, WSL: true, Devices: []embedgpu.Device{rtx5070}},
			},
		},
		{
			name: "RTX 4090 WSL2 Linux x64 cubin works on CUDA 12.4 driver 550",
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "550.54", CUDADriver: 12040, WSL: true, Devices: []embedgpu.Device{rtx4090}},
			},
			wantPacks: []string{PackLlamaCUDA},
		},
		{
			name: "A100 Linux x64 PTX works on CUDA 12.8 driver 570",
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "570.26", CUDADriver: 12080, Devices: []embedgpu.Device{a100}},
			},
			wantPacks: []string{PackLlamaCUDA},
		},
		{
			name: "A100 Linux x64 PTX rejected below CUDA 12.8 driver 570",
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "560.35", CUDADriver: 12060, Devices: []embedgpu.Device{a100}},
			},
		},
		{
			name: "B200 Linux x64 PTX works on driver 580",
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.95", CUDADriver: 13000, Devices: []embedgpu.Device{b200}},
			},
			wantPacks: []string{PackLlamaCUDA},
		},
		{
			name:  "A100 datacenter face model skips llama-cuda pack",
			model: FaceModel,
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.95", CUDADriver: 13040, Devices: []embedgpu.Device{a100}},
			},
		},
		{
			name: "B300 Linux arm64 cubin works on CUDA 13.0 driver 580",
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "arm64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.95", CUDADriver: 13000, Devices: []embedgpu.Device{b300}},
			},
			wantPacks: []string{PackLlamaCUDA},
		},
		{
			name: "GB10 bare metal Linux arm64 selects llama-cuda and TensorRT RTX",
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "arm64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.95", CUDADriver: 13000, Devices: []embedgpu.Device{gb10}},
			},
			wantPacks: []string{PackLlamaCUDA, PackTensorRTRTX},
		},
		{
			name: "GH200 Linux arm64 PTX rejected on CUDA 13.4 driver 615",
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "arm64",
				NVIDIA: embedgpu.NVIDIA{Driver: "615.10", CUDADriver: 13040, Devices: []embedgpu.Device{gh200}},
			},
		},
		{
			name: "GH200 Linux arm64 PTX works on CUDA 13.5 driver 620",
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "arm64",
				NVIDIA: embedgpu.NVIDIA{Driver: "620.00", CUDADriver: 13050, Devices: []embedgpu.Device{gh200}},
			},
			wantPacks: []string{PackLlamaCUDA},
		},
		{
			name: "B300 Windows x64 cubin works on driver 580",
			report: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13000, Devices: []embedgpu.Device{b300}},
			},
			wantPacks: []string{PackLlamaCUDA},
		},
		{
			name: "ineligible A100 first before eligible B300 on Windows x64 driver 580 selects no pack",
			report: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13000, Devices: []embedgpu.Device{
					{Index: 0, Name: "A100", CC: "8.0"},
					{Index: 1, Name: "B300", CC: "10.3"},
				}},
			},
		},
		{
			name: "ineligible T4 first before eligible B300 on Windows x64 driver 580 selects no pack",
			report: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13000, Devices: []embedgpu.Device{
					{Index: 0, Name: "Tesla T4", CC: "7.5"},
					{Index: 1, Name: "B300", CC: "10.3"},
				}},
			},
		},
		{
			name: "eligible B300 first before ineligible A100 on Windows x64 driver 580 selects llama-cuda",
			report: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13000, Devices: []embedgpu.Device{
					{Index: 0, Name: "B300", CC: "10.3"},
					{Index: 1, Name: "A100", CC: "8.0"},
				}},
			},
			wantPacks: []string{PackLlamaCUDA},
		},
		{
			name: "missing CUDA ordinal 0 with eligible ordinal 1 selects no pack",
			report: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13000, Devices: []embedgpu.Device{
					{Index: 1, Name: "B300", CC: "10.3"},
				}},
			},
		},
		{
			name: "TCC RTX 5070 Windows x64 skips TensorRT RTX and uses llama-cuda cubin",
			report: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13000, Devices: []embedgpu.Device{tccRTX5070}},
			},
			wantPacks: []string{PackLlamaCUDA},
		},
		{
			name: "RTX 2080 Windows x64 PTX rejected below CUDA 13.5 driver 620",
			report: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13040, Devices: []embedgpu.Device{rtx2080}},
			},
		},
		{
			name: "TCC A100 Windows x64 PTX works on CUDA 13.5 driver 620",
			report: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "620.00", CUDADriver: 13050, Devices: []embedgpu.Device{tccA100}},
			},
			wantPacks: []string{PackLlamaCUDA},
		},
		{
			name: "Pascal GPU selects no pack",
			report: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "620.00", CUDADriver: 13050, Devices: []embedgpu.Device{pascal}},
			},
		},
		{
			name:   "Apple silicon selects no pack",
			report: embedgpu.Report{GOOS: "darwin", GOARCH: "arm64"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []GPUPack
			if tc.model != "" {
				got = PacksForModel(tc.model, tc.report)
			} else {
				got = PacksForProbe(tc.report)
			}
			var names []string
			for _, p := range got {
				names = append(names, p.Name)
			}
			assert.Equal(t, tc.wantPacks, names)
		})
	}
}

func makeSyntheticZip(t *testing.T, files map[string][]byte) []byte {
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

func makeSyntheticTarGz(t *testing.T, files map[string][]byte, links map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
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
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func TestDownloadAndExtractPackWheelAndVerify(t *testing.T) {
	wheelBytes := makeSyntheticZip(t, map[string][]byte{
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

	packDir := GPUPackDir(bundle, PackTensorRTRTX)
	libPath, err := VerifyPack(bundle, pack)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(packDir, pack.Library), libPath)
	assert.NoFileExists(t, filepath.Join(packDir, "__init__.py"))
	// No symlinks are invented for wheel libraries.
	assert.NoFileExists(t, filepath.Join(packDir, "libtensorrt_rtx.so.1"))

	// Corrupting one extracted file must fail VerifyPack before use.
	require.NoError(t, os.WriteFile(libPath, []byte("tampered-elf-byt"), 0o600))
	_, err = VerifyPack(bundle, pack)
	require.ErrorIs(t, err, errPackVerification)
	installed, err := PackInstalled(bundle, pack, true)
	require.NoError(t, err)
	assert.False(t, installed)
}

func TestDownloadAndExtractPackLlamaCUDATarGzAndZip(t *testing.T) {
	t.Run("linux tar.gz extracts only requested backend and cudart libraries", func(t *testing.T) {
		llamaTar := makeSyntheticTarGz(t,
			map[string][]byte{
				"llama-b13146/libggml-cuda.so":    []byte("cuda-backend-elf"),
				"llama-b13146/libllama.so.1.1.1":  []byte("duplicate-llama-ignored"),
				"llama-b13146/libggml-cpu-x64.so": []byte("duplicate-cpu-ignored"),
				"llama-b13146/llama-server":       []byte("cli-ignored"),
				"llama-b13146/LICENSE":            []byte("license-ignored"),
			},
			map[string]string{
				"llama-b13146/libllama.so": "libllama.so.1.1.1",
			},
		)
		cudartTar := makeSyntheticTarGz(t,
			map[string][]byte{
				"cudart/libcudart.so.12":   []byte("cudart-elf"),
				"cudart/libcublas.so.12":   []byte("cublas-elf"),
				"cudart/libcublasLt.so.12": []byte("cublasLt-elf"),
			},
			nil,
		)
		llamaSum := sha256.Sum256(llamaTar)
		cudartSum := sha256.Sum256(cudartTar)

		// Truncated response must never publish a partial pack into packs/<name>/.
		truncated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(llamaTar[:len(llamaTar)/2])
		}))
		defer truncated.Close()

		pack := GPUPack{
			Name:         PackLlamaCUDA,
			Kind:         PackKindLlamaBackend,
			GOOS:         "linux",
			GOARCH:       "amd64",
			Library:      "libggml-cuda.so",
			ExtractFiles: []string{"libggml-cuda.so", "libcudart.so.12", "libcublas.so.12", "libcublasLt.so.12"},
			Archives: []Asset{
				{
					Name:   "llama-cuda.tar.gz",
					URL:    truncated.URL + "/llama-cuda.tar.gz",
					Digest: hex.EncodeToString(llamaSum[:]),
					Size:   int64(len(llamaTar)),
				},
				{
					Name:   "cudart-cuda.tar.gz",
					URL:    truncated.URL + "/cudart-cuda.tar.gz",
					Digest: hex.EncodeToString(cudartSum[:]),
					Size:   int64(len(cudartTar)),
				},
			},
		}
		bundle := t.TempDir()
		require.Error(t, DownloadAndExtractPack(t.Context(), truncated.Client(), bundle, t.TempDir(), pack, nil))
		assert.NoDirExists(t, GPUPackDir(bundle, PackLlamaCUDA), "partial download must not land in packs/")

		full := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/llama-cuda.tar.gz":
				_, _ = w.Write(llamaTar)
			case "/cudart-cuda.tar.gz":
				_, _ = w.Write(cudartTar)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer full.Close()
		pack.Archives[0].URL = full.URL + "/llama-cuda.tar.gz"
		pack.Archives[1].URL = full.URL + "/cudart-cuda.tar.gz"

		require.NoError(t, DownloadAndExtractPack(t.Context(), full.Client(), bundle, t.TempDir(), pack, nil))
		packDir := GPUPackDir(bundle, PackLlamaCUDA)
		libPath, err := VerifyPack(bundle, pack)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(packDir, "libggml-cuda.so"), libPath)
		for _, want := range pack.ExtractFiles {
			assert.FileExists(t, filepath.Join(packDir, want))
		}
		for _, skipped := range []string{"libllama.so.1.1.1", "libllama.so", "libggml-cpu-x64.so", "llama-server", "LICENSE"} {
			assert.NoFileExists(t, filepath.Join(packDir, skipped))
		}
	})

	t.Run("windows zip extracts only requested DLLs", func(t *testing.T) {
		llamaZip := makeSyntheticZip(t, map[string][]byte{
			"ggml-cuda.dll":    []byte("cuda-dll"),
			"llama.dll":        []byte("duplicate-llama-ignored"),
			"ggml-cpu-x64.dll": []byte("duplicate-cpu-ignored"),
			"llama-cli.exe":    []byte("exe-ignored"),
		})
		cudartZip := makeSyntheticZip(t, map[string][]byte{
			"cudart64_13.dll":   []byte("cudart-dll"),
			"cublas64_13.dll":   []byte("cublas-dll"),
			"cublasLt64_13.dll": []byte("cublasLt-dll"),
		})
		llamaSum := sha256.Sum256(llamaZip)
		cudartSum := sha256.Sum256(cudartZip)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/llama.zip":
				_, _ = w.Write(llamaZip)
			case "/cudart.zip":
				_, _ = w.Write(cudartZip)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		pack := GPUPack{
			Name:         PackLlamaCUDA,
			Kind:         PackKindLlamaBackend,
			GOOS:         "windows",
			GOARCH:       "amd64",
			Library:      "ggml-cuda.dll",
			ExtractFiles: []string{"ggml-cuda.dll", "cudart64_13.dll", "cublas64_13.dll", "cublasLt64_13.dll"},
			Archives: []Asset{
				{
					Name:   "llama.zip",
					URL:    server.URL + "/llama.zip",
					Digest: hex.EncodeToString(llamaSum[:]),
					Size:   int64(len(llamaZip)),
				},
				{
					Name:   "cudart.zip",
					URL:    server.URL + "/cudart.zip",
					Digest: hex.EncodeToString(cudartSum[:]),
					Size:   int64(len(cudartZip)),
				},
			},
		}
		bundle := t.TempDir()
		require.NoError(t, DownloadAndExtractPack(t.Context(), server.Client(), bundle, t.TempDir(), pack, nil))
		packDir := GPUPackDir(bundle, PackLlamaCUDA)
		libPath, err := VerifyPack(bundle, pack)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(packDir, "ggml-cuda.dll"), libPath)
		for _, want := range pack.ExtractFiles {
			assert.FileExists(t, filepath.Join(packDir, want))
		}
		for _, skipped := range []string{"llama.dll", "ggml-cpu-x64.dll", "llama-cli.exe"} {
			assert.NoFileExists(t, filepath.Join(packDir, skipped))
		}
	})

	t.Run("missing required extract file fails extraction", func(t *testing.T) {
		incompleteTar := makeSyntheticTarGz(t, map[string][]byte{
			"llama-b13146/libggml-cuda.so": []byte("cuda-backend-elf"),
		}, nil)
		sum := sha256.Sum256(incompleteTar)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(incompleteTar)
		}))
		defer server.Close()

		pack := GPUPack{
			Name:         PackLlamaCUDA,
			Kind:         PackKindLlamaBackend,
			GOOS:         "linux",
			GOARCH:       "amd64",
			Library:      "libggml-cuda.so",
			ExtractFiles: []string{"libggml-cuda.so", "libcudart.so.12"},
			Archives: []Asset{{
				Name:   "llama-cuda.tar.gz",
				URL:    server.URL + "/llama-cuda.tar.gz",
				Digest: hex.EncodeToString(sum[:]),
				Size:   int64(len(incompleteTar)),
			}},
		}
		bundle := t.TempDir()
		err := DownloadAndExtractPack(t.Context(), server.Client(), bundle, t.TempDir(), pack, nil)
		require.ErrorContains(t, err, "libcudart.so.12")
		assert.NoDirExists(t, GPUPackDir(bundle, PackLlamaCUDA))
	})
}

func TestDownloadAndExtractPackRepairCorruptAndOutdated(t *testing.T) {
	wheelBytes := makeSyntheticZip(t, map[string][]byte{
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
	err = publishPackDir(t.Context(), bundle, filepath.Join(t.TempDir(), "does-not-exist"), dest, pack)
	require.Error(t, err)
	restored, err := os.ReadFile(sentinel)
	require.NoError(t, err)
	assert.Equal(t, []byte("prior-state"), restored)
	backups, err := filepath.Glob(filepath.Join(filepath.Dir(dest), ".backup-*"))
	require.NoError(t, err)
	assert.Empty(t, backups)
}

type cancelOnCloseBody struct {
	io.Reader
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	b.cancel()
	return nil
}

type staticRoundTripper func(*http.Request) (*http.Response, error)

func (f staticRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDownloadAndExtractPackCancelDuringExtraction(t *testing.T) {
	tarV1 := makeSyntheticTarGz(t, map[string][]byte{
		"llama-b13146/libggml-cuda.so": []byte("cuda-v1-bytes"),
	}, nil)
	tarV1Sum := sha256.Sum256(tarV1)

	tarV2 := makeSyntheticTarGz(t, map[string][]byte{
		"llama-b13146/libggml-cuda.so": bytes.Repeat([]byte("cuda-v2-bytes-"), 2048),
		"cudart/libcudart.so.12":       bytes.Repeat([]byte("cudart-v2-bytes-"), 2048),
	}, nil)
	tarV2Sum := sha256.Sum256(tarV2)

	wheelV2 := makeSyntheticZip(t, map[string][]byte{
		"pkg/libonnxruntime_providers_nv_tensorrt_rtx.so": bytes.Repeat([]byte("plugin-v2-"), 2048),
		"pkg/libtensorrt_rtx.so.1.8.1":                    bytes.Repeat([]byte("trt-v2-"), 2048),
	})
	wheelV2Sum := sha256.Sum256(wheelV2)

	for _, tc := range []struct {
		name        string
		archiveName string
		archiveData []byte
		archiveSum  [32]byte
		packName    string
		kind        string
		library     string
	}{
		{
			name:        "tar.gz multi-file archive",
			archiveName: "llama-cuda.tar.gz",
			archiveData: tarV2,
			archiveSum:  tarV2Sum,
			packName:    PackLlamaCUDA,
			kind:        PackKindLlamaBackend,
			library:     "libggml-cuda.so",
		},
		{
			name:        "wheel multi-file archive",
			archiveName: "plugin.whl",
			archiveData: wheelV2,
			archiveSum:  wheelV2Sum,
			packName:    PackTensorRTRTX,
			kind:        PackKindORTPlugin,
			library:     "libonnxruntime_providers_nv_tensorrt_rtx.so",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client := &http.Client{
				Transport: staticRoundTripper(func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Status:     "200 OK",
						Header:     make(http.Header),
						Body:       &cancelOnCloseBody{Reader: bytes.NewReader(tc.archiveData), cancel: cancel},
						Request:    r,
					}, nil
				}),
			}
			pack := GPUPack{
				Name:    tc.packName,
				Kind:    tc.kind,
				GOOS:    "linux",
				GOARCH:  "amd64",
				Library: tc.library,
				Archives: []Asset{{
					Name:   tc.archiveName,
					URL:    "http://example.invalid/" + tc.archiveName,
					Digest: hex.EncodeToString(tc.archiveSum[:]),
					Size:   int64(len(tc.archiveData)),
				}},
			}
			bundle := t.TempDir()
			err := DownloadAndExtractPack(ctx, client, bundle, t.TempDir(), pack, nil)
			require.ErrorIs(t, err, context.Canceled)
			assert.NoDirExists(t, GPUPackDir(bundle, pack.Name), "canceled extraction must not publish pack")
		})
	}

	t.Run("preserves existing installed pack", func(t *testing.T) {
		bundle := t.TempDir()
		oldClient := &http.Client{
			Transport: staticRoundTripper(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewReader(tarV1)),
					Request:    r,
				}, nil
			}),
		}
		oldPack := GPUPack{
			Name:    PackLlamaCUDA,
			Kind:    PackKindLlamaBackend,
			GOOS:    "linux",
			GOARCH:  "amd64",
			Library: "libggml-cuda.so",
			Archives: []Asset{{
				Name:   "llama-v1.tar.gz",
				URL:    "http://example.invalid/llama-v1.tar.gz",
				Digest: hex.EncodeToString(tarV1Sum[:]),
				Size:   int64(len(tarV1)),
			}},
		}
		require.NoError(t, DownloadAndExtractPack(t.Context(), oldClient, bundle, t.TempDir(), oldPack, nil))
		oldLib, err := VerifyPack(bundle, oldPack)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		newClient := &http.Client{
			Transport: staticRoundTripper(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     make(http.Header),
					Body:       &cancelOnCloseBody{Reader: bytes.NewReader(tarV2), cancel: cancel},
					Request:    r,
				}, nil
			}),
		}
		newPack := GPUPack{
			Name:    PackLlamaCUDA,
			Kind:    PackKindLlamaBackend,
			GOOS:    "linux",
			GOARCH:  "amd64",
			Library: "libggml-cuda.so",
			Archives: []Asset{{
				Name:   "llama-v2.tar.gz",
				URL:    "http://example.invalid/llama-v2.tar.gz",
				Digest: hex.EncodeToString(tarV2Sum[:]),
				Size:   int64(len(tarV2)),
			}},
		}
		err = DownloadAndExtractPack(ctx, newClient, bundle, t.TempDir(), newPack, nil)
		require.ErrorIs(t, err, context.Canceled)

		verifiedLib, err := VerifyPack(bundle, oldPack)
		require.NoError(t, err, "existing installed pack must remain untouched and usable")
		assert.Equal(t, oldLib, verifiedLib)
		gotBytes, err := os.ReadFile(verifiedLib)
		require.NoError(t, err)
		assert.Equal(t, []byte("cuda-v1-bytes"), gotBytes)
	})

	t.Run("mid-extraction cancellation aborts before finishing multi-file archives", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			archiveName string
			archiveData []byte
			archiveSum  [32]byte
			packName    string
			kind        string
			library     string
		}{
			{
				name:        "tar.gz",
				archiveName: "llama-cuda.tar.gz",
				archiveData: tarV2,
				archiveSum:  tarV2Sum,
				packName:    PackLlamaCUDA,
				kind:        PackKindLlamaBackend,
				library:     "libggml-cuda.so",
			},
			{
				name:        "wheel",
				archiveName: "plugin.whl",
				archiveData: wheelV2,
				archiveSum:  wheelV2Sum,
				packName:    PackTensorRTRTX,
				kind:        PackKindORTPlugin,
				library:     "libonnxruntime_providers_nv_tensorrt_rtx.so",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				client := &http.Client{
					Transport: staticRoundTripper(func(r *http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: http.StatusOK,
							Status:     "200 OK",
							Header:     make(http.Header),
							Body:       io.NopCloser(bytes.NewReader(tc.archiveData)),
							Request:    r,
						}, nil
					}),
				}
				pack := GPUPack{
					Name:    tc.packName,
					Kind:    tc.kind,
					GOOS:    "linux",
					GOARCH:  "amd64",
					Library: tc.library,
					Archives: []Asset{{
						Name:   tc.archiveName,
						URL:    "http://example.invalid/" + tc.archiveName,
						Digest: hex.EncodeToString(tc.archiveSum[:]),
						Size:   int64(len(tc.archiveData)),
					}},
				}
				bundle := t.TempDir()
				stage := t.TempDir()
				var reads int
				wrap := func(r io.Reader) io.Reader {
					return &cancelAfterFirstReadReader{r: r, cancel: cancel, reads: &reads}
				}
				err := downloadAndExtractPack(ctx, client, "", bundle, stage, pack, nil, wrap)
				require.ErrorIs(t, err, context.Canceled)
				assert.Equal(t, 1, reads, "copy must stop after the first partial library read cancels the context")
				assert.NoDirExists(t, GPUPackDir(bundle, pack.Name), "canceled mid-extraction must not publish pack")
			})
		}
	})

	t.Run("publish checks context before touching existing pack", func(t *testing.T) {
		bundle := t.TempDir()
		dest := GPUPackDir(bundle, PackLlamaCUDA)
		require.NoError(t, os.MkdirAll(dest, 0o700))
		sentinel := filepath.Join(dest, "existing.so")
		require.NoError(t, os.WriteFile(sentinel, []byte("keep-me"), 0o600))
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		pack := GPUPack{
			Name:    PackLlamaCUDA,
			Kind:    PackKindLlamaBackend,
			GOOS:    "linux",
			GOARCH:  "amd64",
			Library: "libggml-cuda.so",
			Archives: []Asset{{
				Name:   "llama-v2.tar.gz",
				URL:    "http://example.invalid/llama-v2.tar.gz",
				Digest: hex.EncodeToString(tarV2Sum[:]),
				Size:   int64(len(tarV2)),
			}},
		}
		err := publishPackDir(canceled, bundle, t.TempDir(), dest, pack)
		require.ErrorIs(t, err, context.Canceled)
		got, err := os.ReadFile(sentinel)
		require.NoError(t, err)
		assert.Equal(t, []byte("keep-me"), got)
	})
}

type cancelAfterFirstReadReader struct {
	r      io.Reader
	cancel context.CancelFunc
	reads  *int
}

func (c *cancelAfterFirstReadReader) Read(p []byte) (int, error) {
	// Read a small slice on the first read so cancellation fires mid-stream
	// before the entire archive or entry is consumed.
	if *c.reads == 0 && len(p) > 64 {
		p = p[:64]
	}
	n, err := c.r.Read(p)
	*c.reads++
	if *c.reads == 1 {
		c.cancel()
	}
	return n, err
}

// Pack metadata names files that extraction writes on every OS, so a name
// Windows cannot create must fail validation everywhere.
func TestGPUPackRejectsNonPortableFileNames(t *testing.T) {
	for _, name := range []string{"NUL.dll", "lib.so.", "a:b.dll", "../escape.so"} {
		t.Run(name, func(t *testing.T) {
			pack := GPUPacks()[0]
			pack.Library = name
			require.Error(t, pack.Validate())
		})
	}
}

func TestSupportsLlamaCUDAByDriver(t *testing.T) {
	report := embedgpu.Report{GOOS: "linux", GOARCH: "amd64", NVIDIA: embedgpu.NVIDIA{Driver: "620.70", Devices: []embedgpu.Device{{Index: 0, CC: "12.0"}}}}
	assert.True(t, SupportsLlamaCUDAByDriver(report))
	report.NVIDIA.Driver = " 620.70 "
	assert.True(t, SupportsLlamaCUDAByDriver(report))
	for _, driver := range []string{"620.bad", "620.", ".70", " "} {
		report.NVIDIA.Driver = driver
		assert.False(t, SupportsLlamaCUDAByDriver(report), "driver %q", driver)
	}
	report.NVIDIA.Driver = "470.10"
	assert.False(t, SupportsLlamaCUDAByDriver(report))
	report.NVIDIA.Driver = ""
	assert.False(t, SupportsLlamaCUDAByDriver(report))
	report.NVIDIA.Driver = "620.70"
	report.GOOS = "freebsd"
	assert.False(t, SupportsLlamaCUDAByDriver(report))
}
