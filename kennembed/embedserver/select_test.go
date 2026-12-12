package embedserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedgpu"
)

func TestSelectTextEngineOrder(t *testing.T) {
	rtx5070 := embedgpu.Device{Index: 0, Name: "NVIDIA GeForce RTX 5070", CC: "12.0"}
	rtx4090 := embedgpu.Device{Index: 0, Name: "NVIDIA GeForce RTX 4090", CC: "8.9"}
	rtx3090 := embedgpu.Device{Index: 0, Name: "NVIDIA GeForce RTX 3090", CC: "8.6"}
	a100 := embedgpu.Device{Index: 0, Name: "NVIDIA A100", CC: "8.0"}
	gh200 := embedgpu.Device{Index: 0, Name: "NVIDIA GH200", CC: "9.0"}
	b300 := embedgpu.Device{Index: 0, Name: "NVIDIA B300", CC: "10.3"}
	t4 := embedgpu.Device{Index: 0, Name: "Tesla T4", CC: "7.5"}
	pascal := embedgpu.Device{Index: 0, Name: "GTX 1080", CC: "6.1"}

	for _, tc := range []struct {
		name  string
		probe embedgpu.Report
		want  []string
	}{
		{
			name:  "Apple silicon",
			probe: embedgpu.Report{GOOS: "darwin", GOARCH: "arm64"},
			want:  []string{"llama-metal", "cpu"},
		},
		{
			name:  "Intel Mac",
			probe: embedgpu.Report{GOOS: "darwin", GOARCH: "amd64"},
			want:  []string{"cpu"},
		},
		{
			name: "NVIDIA RTX 5070 Windows bare metal uses llama-cuda for text (not TensorRT RTX)",
			probe: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13000, Devices: []embedgpu.Device{rtx5070}},
			},
			want: []string{"llama-cuda", "llama-vulkan", "cpu"},
		},
		{
			name: "NVIDIA RTX 4090 Linux x64 bare metal uses llama-cuda for text",
			probe: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.95.05", CUDADriver: 13040, Devices: []embedgpu.Device{rtx4090}},
			},
			want: []string{"llama-cuda", "llama-vulkan", "cpu"},
		},
		{
			name: "NVIDIA RTX 3090 Linux arm64 bare metal uses llama-cuda for text",
			probe: embedgpu.Report{
				GOOS: "linux", GOARCH: "arm64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.95.05", CUDADriver: 13040, Devices: []embedgpu.Device{rtx3090}},
			},
			want: []string{"llama-cuda", "llama-vulkan", "cpu"},
		},
		{
			name: "NVIDIA A100 Linux x64 datacenter skips TensorRT RTX and uses llama-cuda on driver 570+",
			probe: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "570.26", CUDADriver: 12080, Devices: []embedgpu.Device{a100}},
			},
			want: []string{"llama-cuda", "llama-vulkan", "cpu"},
		},
		{
			name: "NVIDIA B300 Windows datacenter skips TensorRT RTX and uses llama-cuda cubin",
			probe: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13040, Devices: []embedgpu.Device{b300}},
			},
			want: []string{"llama-cuda", "llama-vulkan", "cpu"},
		},
		{
			name: "mixed GPU Windows driver 580 with ineligible A100 first and eligible B300 second skips llama-cuda",
			probe: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13040, Devices: []embedgpu.Device{
					{Index: 0, Name: "NVIDIA A100", CC: "8.0"},
					{Index: 1, Name: "NVIDIA B300", CC: "10.3"},
				}},
			},
			want: []string{"llama-vulkan", "cpu"},
		},
		{
			name: "mixed GPU Windows driver 580 with eligible B300 first and ineligible A100 second uses llama-cuda",
			probe: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13040, Devices: []embedgpu.Device{
					{Index: 0, Name: "NVIDIA B300", CC: "10.3"},
					{Index: 1, Name: "NVIDIA A100", CC: "8.0"},
				}},
			},
			want: []string{"llama-cuda", "llama-vulkan", "cpu"},
		},
		{
			name: "NVIDIA T4 Linux x64 skips TensorRT RTX",
			probe: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.95.05", CUDADriver: 13040, Devices: []embedgpu.Device{t4}},
			},
			want: []string{"llama-cuda", "llama-vulkan", "cpu"},
		},
		{
			name: "NVIDIA GH200 Linux arm64 PTX needs CUDA 13.5 driver 620+",
			probe: embedgpu.Report{
				GOOS: "linux", GOARCH: "arm64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.95.05", CUDADriver: 13040, Devices: []embedgpu.Device{gh200}},
			},
			want: []string{"llama-vulkan", "cpu"},
		},
		{
			name: "NVIDIA GH200 Linux arm64 with driver 620 selects llama-cuda",
			probe: embedgpu.Report{
				GOOS: "linux", GOARCH: "arm64",
				NVIDIA: embedgpu.NVIDIA{Driver: "620.00", CUDADriver: 13050, Devices: []embedgpu.Device{gh200}},
			},
			want: []string{"llama-cuda", "llama-vulkan", "cpu"},
		},
		{
			name: "NVIDIA RTX 5070 under WSL2 skips TensorRT RTX and Vulkan",
			probe: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13040, WSL: true, Devices: []embedgpu.Device{rtx5070}},
			},
			want: []string{"llama-cuda", "cpu"},
		},
		{
			name: "NVIDIA RTX 5070 Linux x64 driver 575 skips TensorRT RTX but runs llama-cuda 12.8",
			probe: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "575.51", CUDADriver: 12090, Devices: []embedgpu.Device{rtx5070}},
			},
			want: []string{"llama-cuda", "llama-vulkan", "cpu"},
		},
		{
			name: "NVIDIA RTX 5070 Windows driver 575 falls back to Vulkan then CPU",
			probe: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "575.51", CUDADriver: 12090, Devices: []embedgpu.Device{rtx5070}},
			},
			want: []string{"llama-vulkan", "cpu"},
		},
		{
			name: "Pascal GPU out of scope for NVIDIA packs",
			probe: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "620.00", CUDADriver: 13050, Devices: []embedgpu.Device{pascal}},
			},
			want: []string{"llama-vulkan", "cpu"},
		},
		{
			name: "AMD Radeon Linux",
			probe: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				Vendors: []embedgpu.Vendor{{VendorID: embedgpu.VendorAMD, Name: "AMD"}},
			},
			want: []string{"llama-vulkan", "cpu"},
		},
		{
			name: "Intel GPU Windows",
			probe: embedgpu.Report{
				GOOS: "windows", GOARCH: "amd64",
				Vendors: []embedgpu.Vendor{{VendorID: embedgpu.VendorIntel, Name: "Intel"}},
			},
			want: []string{"llama-vulkan", "cpu"},
		},
		{
			name:  "Windows arm64 Vulkan then CPU",
			probe: embedgpu.Report{GOOS: "windows", GOARCH: "arm64"},
			want:  []string{"llama-vulkan", "cpu"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tried []string
			var cpuReason error
			fakeCPU := &closeCounter{}
			specs := make([]textEngineSpec, len(defaultTextEngines))
			for i, base := range defaultTextEngines {
				spec := base
				spec.open = func(_ context.Context, _ engineEnv, priorErr error) (textRuntime, error) {
					tried = append(tried, spec.name)
					if spec.name == "cpu" {
						cpuReason = priorErr
						return fakeCPU, nil
					}
					return nil, errors.New(spec.name + " unavailable")
				}
				specs[i] = spec
			}
			got, err := selectTextEngine(t.Context(), engineEnv{probe: tc.probe}, specs)
			require.NoError(t, err)
			assert.Same(t, fakeCPU, got)
			assert.Equal(t, tc.want, tried)
			if len(tc.want) > 1 {
				assert.Error(t, cpuReason, "CPU fallback must capture prior GPU failures")
			} else {
				assert.NoError(t, cpuReason, "CPU-only hosts must have nil fallback reason")
			}
		})
	}
}

func TestSelectTextEngineStopsFallbackAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var tried []string
	always := func(embedgpu.Report) bool { return true }
	specs := []textEngineSpec{
		{name: "llama-metal", match: always, open: func(context.Context, engineEnv, error) (textRuntime, error) {
			tried = append(tried, "llama-metal")
			cancel() // the caller gives up while the GPU load is failing
			return nil, errors.New("GPU load failed")
		}},
		{name: "cpu", match: always, open: func(context.Context, engineEnv, error) (textRuntime, error) {
			tried = append(tried, "cpu")
			return nil, errors.New("must not load after cancellation")
		}},
	}
	_, err := selectTextEngine(ctx, engineEnv{}, specs)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []string{"llama-metal"}, tried)
}

func TestSelectFaceEngineOrderAndFallbackLog(t *testing.T) {
	rtx5070 := embedgpu.Device{Index: 0, Name: "RTX 5070", CC: "12.0"}
	a100 := embedgpu.Device{Index: 0, Name: "A100", CC: "8.0"}

	for _, tc := range []struct {
		name    string
		probe   embedgpu.Report
		want    []string
		wantLog string
	}{
		{
			name:    "macOS CoreML then CPU",
			probe:   embedgpu.Report{GOOS: "darwin", GOARCH: "arm64"},
			want:    []string{"coreml", "cpu"},
			wantLog: "CoreML is unavailable, running yunet.onnx on the CPU:",
		},
		{
			name: "NVIDIA RTX bare metal",
			probe: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.95", CUDADriver: 13040, Devices: []embedgpu.Device{rtx5070}},
			},
			want:    []string{"tensorrt-rtx", "cpu"},
			wantLog: "tensorrt-rtx is unavailable, running yunet.onnx on the CPU:",
		},
		{
			name: "NVIDIA datacenter or WSL2 runs faces directly on CPU without fallback noise",
			probe: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				NVIDIA: embedgpu.NVIDIA{Driver: "580.95", CUDADriver: 13040, WSL: true, Devices: []embedgpu.Device{a100}},
			},
			want: []string{"cpu"},
		},
		{
			name: "AMD Linux CPU only without fallback noise",
			probe: embedgpu.Report{
				GOOS: "linux", GOARCH: "amd64",
				Vendors: []embedgpu.Vendor{{VendorID: embedgpu.VendorAMD, Name: "AMD"}},
			},
			want: []string{"cpu"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tried []string
			var log bytes.Buffer
			fakeCPU := &ort{providerName: cpuProvider}
			specs := make([]faceEngineSpec, len(defaultFaceEngines))
			for i, base := range defaultFaceEngines {
				spec := base
				spec.open = func(_ context.Context, _ engineEnv) (*ort, error) {
					tried = append(tried, spec.name)
					if spec.name == "cpu" {
						return fakeCPU, nil
					}
					return nil, errors.New(spec.name + " failed")
				}
				specs[i] = spec
			}
			got, err := selectFaceEngine(t.Context(), engineEnv{probe: tc.probe, modelFile: "/models/yunet.onnx", log: &log}, specs)
			require.NoError(t, err)
			assert.Same(t, fakeCPU, got)
			assert.Equal(t, tc.want, tried)
			if tc.wantLog != "" {
				assert.Equal(t, 1, bytes.Count(log.Bytes(), []byte("\n")))
				assert.Contains(t, log.String(), tc.wantLog)
			} else {
				assert.Empty(t, log.String())
			}
		})
	}
}

func TestServerDiscoversLateGPUPacks(t *testing.T) {
	dir := t.TempDir()
	library := filepath.Join(dir, "libonnxruntime.so")
	require.NoError(t, os.WriteFile(library, nil, 0o600))
	probe := embedgpu.Report{GOOS: "linux", GOARCH: "amd64", NVIDIA: embedgpu.NVIDIA{Driver: "580.88", CUDADriver: 13000, Devices: []embedgpu.Device{{Index: 0, CC: "8.9"}}}}
	m, err := openModelsWithProbe(t.Context(), dir, library, "", probe, io.Discard)
	require.NoError(t, err)
	defer func() { require.NoError(t, m.Close()) }()
	for _, name := range []string{packLlamaCUDA, packTensorRTRTX} {
		t.Run(name, func(t *testing.T) {
			_, err := m.env.packLibrary(name)
			require.Error(t, err)
			pack, ok := embedassets.GPUPackByName(name, probe.GOOS, probe.GOARCH)
			require.True(t, ok)
			dst := embedassets.GPUPackDir(dir, name)
			require.NoError(t, os.MkdirAll(dst, 0o700))
			manifest := embedassets.PackManifest{Schema: 1, Pack: name, Kind: pack.Kind, Library: pack.Library, ArchiveDigests: pack.ArchiveDigests()}
			files := pack.ExtractFiles
			if len(files) == 0 {
				files = []string{pack.Library}
			}
			for _, file := range files {
				data := []byte("library")
				manifest.Files = append(manifest.Files, embedassets.Asset{Name: file, Size: int64(len(data)), Digest: fmt.Sprintf("%x", sha256.Sum256(data))})
				require.NoError(t, os.WriteFile(filepath.Join(dst, file), data, 0o600))
			}
			raw, err := json.Marshal(manifest)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dst, "manifest.json"), raw, 0o600))
			// Publishing a corrupt pack must not poison the next load either.
			lib := filepath.Join(dst, pack.Library)
			require.NoError(t, os.WriteFile(lib, []byte("corrupt"), 0o600))
			_, err = m.env.packLibrary(name)
			require.Error(t, err)
			require.NoError(t, os.WriteFile(lib, []byte("library"), 0o600))
			path, err := m.env.packLibrary(name)
			require.NoError(t, err)
			assert.Equal(t, lib, path)
		})
	}
}
