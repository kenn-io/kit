package embedassets

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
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
	condaV1 := makeSyntheticConda(t, "ort-v1", map[string][]byte{
		"lib/libonnxruntime.so.1.32.0":         []byte("ort-v1-bytes"),
		"lib/libonnxruntime_providers_cuda.so": []byte("cuda-v1-bytes"),
	}, nil)
	condaV1Sum := sha256.Sum256(condaV1)

	condaV2 := makeSyntheticConda(t, "ort-v2", map[string][]byte{
		"lib/libonnxruntime.so.1.32.0":         bytes.Repeat([]byte("ort-v2-bytes-"), 2048),
		"lib/libonnxruntime_providers_cuda.so": bytes.Repeat([]byte("cuda-v2-bytes-"), 2048),
		"lib/libcublas.so.13.8.0.4":            bytes.Repeat([]byte("cublas-v2-bytes-"), 2048),
	}, nil)
	condaV2Sum := sha256.Sum256(condaV2)

	wheelV2 := makeSyntheticWheel(t, map[string][]byte{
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
			name:        "conda multi-file archive",
			archiveName: "ort.conda",
			archiveData: condaV2,
			archiveSum:  condaV2Sum,
			packName:    PackCUDA13,
			kind:        PackKindORTCore,
			library:     "libonnxruntime.so.1.32.0",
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
					Body:       io.NopCloser(bytes.NewReader(condaV1)),
					Request:    r,
				}, nil
			}),
		}
		oldPack := GPUPack{
			Name:    PackCUDA13,
			Kind:    PackKindORTCore,
			GOOS:    "linux",
			GOARCH:  "amd64",
			Library: "libonnxruntime.so.1.32.0",
			Archives: []Asset{{
				Name:   "ort-v1.conda",
				URL:    "http://example.invalid/ort-v1.conda",
				Digest: hex.EncodeToString(condaV1Sum[:]),
				Size:   int64(len(condaV1)),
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
					Body:       &cancelOnCloseBody{Reader: bytes.NewReader(condaV2), cancel: cancel},
					Request:    r,
				}, nil
			}),
		}
		newPack := GPUPack{
			Name:    PackCUDA13,
			Kind:    PackKindORTCore,
			GOOS:    "linux",
			GOARCH:  "amd64",
			Library: "libonnxruntime.so.1.32.0",
			Archives: []Asset{{
				Name:   "ort-v2.conda",
				URL:    "http://example.invalid/ort-v2.conda",
				Digest: hex.EncodeToString(condaV2Sum[:]),
				Size:   int64(len(condaV2)),
			}},
		}
		err = DownloadAndExtractPack(ctx, newClient, bundle, t.TempDir(), newPack, nil)
		require.ErrorIs(t, err, context.Canceled)

		verifiedLib, err := VerifyPack(bundle, oldPack)
		require.NoError(t, err, "existing installed pack must remain untouched and usable")
		assert.Equal(t, oldLib, verifiedLib)
		gotBytes, err := os.ReadFile(verifiedLib)
		require.NoError(t, err)
		assert.Equal(t, []byte("ort-v1-bytes"), gotBytes)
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
				name:        "conda",
				archiveName: "ort.conda",
				archiveData: condaV2,
				archiveSum:  condaV2Sum,
				packName:    PackCUDA13,
				kind:        PackKindORTCore,
				library:     "libonnxruntime.so.1.32.0",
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
				err := downloadAndExtractPack(ctx, client, bundle, stage, pack, nil, wrap)
				require.ErrorIs(t, err, context.Canceled)
				assert.Positive(t, reads, "cancellation must trigger during extraction reads")
				assert.NoDirExists(t, GPUPackDir(bundle, pack.Name), "canceled mid-extraction must not publish pack")
			})
		}
	})

	t.Run("publish checks context before touching existing pack", func(t *testing.T) {
		bundle := t.TempDir()
		dest := GPUPackDir(bundle, PackCUDA13)
		require.NoError(t, os.MkdirAll(dest, 0o700))
		sentinel := filepath.Join(dest, "existing.so")
		require.NoError(t, os.WriteFile(sentinel, []byte("keep-me"), 0o600))
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		pack := GPUPack{
			Name:    PackCUDA13,
			Kind:    PackKindORTCore,
			GOOS:    "linux",
			GOARCH:  "amd64",
			Library: "libonnxruntime.so.1.32.0",
			Archives: []Asset{{
				Name:   "ort-v2.conda",
				URL:    "http://example.invalid/ort-v2.conda",
				Digest: hex.EncodeToString(condaV2Sum[:]),
				Size:   int64(len(condaV2)),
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

func TestVerifyPackChecksLibraryAliases(t *testing.T) {
	wheelBytes := makeSyntheticWheel(t, map[string][]byte{
		"onnxruntime_ep_nv_tensorrt_rtx/libonnxruntime_providers_nv_tensorrt_rtx.so": []byte("plugin-elf-bytes"),
		"onnxruntime_ep_nv_tensorrt_rtx/libtensorrt_rtx.so.1.8.1":                    []byte("trt-elf-bytes"),
	})
	wheelSum := sha256.Sum256(wheelBytes)

	condaBytes := makeSyntheticConda(t, "ort-1.32.0",
		map[string][]byte{
			"lib/libonnxruntime.so.1.32.0":         []byte("ort-cuda-binary"),
			"lib/libonnxruntime_providers_cuda.so": []byte("cuda-provider"),
		},
		map[string]string{
			"lib/libonnxruntime.so": "libonnxruntime.so.1.32.0",
		},
	)
	condaSum := sha256.Sum256(condaBytes)

	for _, archiveTC := range []struct {
		name        string
		packName    string
		kind        string
		library     string
		archiveName string
		archiveData []byte
		archiveSum  [32]byte
		aliasName   string
		wantTarget  string
		wrongTarget string
	}{
		{
			name:        "wheel SONAME alias",
			packName:    PackTensorRTRTX,
			kind:        PackKindORTPlugin,
			library:     "libonnxruntime_providers_nv_tensorrt_rtx.so",
			archiveName: "plugin.whl",
			archiveData: wheelBytes,
			archiveSum:  wheelSum,
			aliasName:   "libtensorrt_rtx.so.1",
			wantTarget:  "libtensorrt_rtx.so.1.8.1",
			wrongTarget: "libonnxruntime_providers_nv_tensorrt_rtx.so",
		},
		{
			name:        "conda symlink alias",
			packName:    PackCUDA13,
			kind:        PackKindORTCore,
			library:     "libonnxruntime.so.1.32.0",
			archiveName: "ort.conda",
			archiveData: condaBytes,
			archiveSum:  condaSum,
			aliasName:   "libonnxruntime.so",
			wantTarget:  "libonnxruntime.so.1.32.0",
			wrongTarget: "libonnxruntime_providers_cuda.so",
		},
	} {
		t.Run(archiveTC.name, func(t *testing.T) {
			for _, damage := range []string{"missing", "dangling", "mis-targeted", "regular-file"} {
				t.Run(damage, func(t *testing.T) {
					var hits int
					client := &http.Client{
						Transport: staticRoundTripper(func(r *http.Request) (*http.Response, error) {
							hits++
							return &http.Response{
								StatusCode: http.StatusOK,
								Status:     "200 OK",
								Header:     make(http.Header),
								Body:       io.NopCloser(bytes.NewReader(archiveTC.archiveData)),
								Request:    r,
							}, nil
						}),
					}
					pack := GPUPack{
						Name:    archiveTC.packName,
						Kind:    archiveTC.kind,
						GOOS:    "linux",
						GOARCH:  "amd64",
						Library: archiveTC.library,
						Archives: []Asset{{
							Name:   archiveTC.archiveName,
							URL:    "http://example.invalid/" + archiveTC.archiveName,
							Digest: hex.EncodeToString(archiveTC.archiveSum[:]),
							Size:   int64(len(archiveTC.archiveData)),
						}},
					}
					bundle := t.TempDir()
					require.NoError(t, DownloadAndExtractPack(t.Context(), client, bundle, t.TempDir(), pack, nil))
					_, err := VerifyPack(bundle, pack)
					require.NoError(t, err)
					assert.Equal(t, 1, hits)

					aliasPath := filepath.Join(GPUPackDir(bundle, pack.Name), archiveTC.aliasName)
					require.NoError(t, os.Remove(aliasPath))
					switch damage {
					case "missing":
						// Already removed.
					case "dangling":
						require.NoError(t, os.Symlink("libmissing.so.9.9.9", aliasPath))
					case "mis-targeted":
						require.NoError(t, os.Symlink(archiveTC.wrongTarget, aliasPath))
					case "regular-file":
						require.NoError(t, os.WriteFile(aliasPath, []byte("not-a-symlink"), 0o600))
					}

					_, err = VerifyPack(bundle, pack)
					require.ErrorIs(t, err, errPackVerification)
					installed, err := PackInstalled(bundle, pack, false)
					require.NoError(t, err)
					assert.False(t, installed, "damaged alias must count as needing repair even without content hashing")
					installed, err = PackInstalled(bundle, pack, true)
					require.NoError(t, err)
					assert.False(t, installed, "damaged alias must count as needing repair")

					// Re-running installation repairs the broken alias.
					require.NoError(t, DownloadAndExtractPack(t.Context(), client, bundle, t.TempDir(), pack, nil))
					assert.Equal(t, 2, hits)
					_, err = VerifyPack(bundle, pack)
					require.NoError(t, err)
					target, err := os.Readlink(aliasPath)
					require.NoError(t, err)
					assert.Equal(t, archiveTC.wantTarget, target)
				})
			}
		})
	}
}
