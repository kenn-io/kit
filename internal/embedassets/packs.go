package embedassets

import (
	"archive/tar"
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/klauspost/compress/zstd"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/internal/embedgpu"
	"go.kenn.io/kit/internal/renamebusy"
)

// Pack kinds distinguish full replacement ONNX Runtime cores from execution
// provider plugins loaded into the base ONNX Runtime 1.32.0 core.
const (
	PackKindORTCore   = "ort-core"
	PackKindORTPlugin = "ort-plugin"

	PackTensorRTRTX = "nvidia-trtrtx"
	PackCUDA13      = "nvidia-cuda13"

	packManifestSchema = 2
	packManifestName   = "manifest.json"
)

// GPUPack describes an on-demand GPU runtime pack downloaded directly from
// official upstream sources (conda-forge and PyPI) into packs/<name>/ beside
// the kennembed binary.
type GPUPack struct {
	Name     string
	Kind     string
	GOOS     string
	GOARCH   string
	Library  string
	Archives []Asset
}

// TotalSize returns the combined download size in bytes of all archives in p.
func (p GPUPack) TotalSize() int64 {
	var total int64
	for _, a := range p.Archives {
		total += a.Size
	}
	return total
}

// ArchiveDigests returns the ordered list of pinned archive SHA-256 digests.
func (p GPUPack) ArchiveDigests() []string {
	out := make([]string, len(p.Archives))
	for i, a := range p.Archives {
		out[i] = a.Digest
	}
	return out
}

// Validate checks pack metadata and pinned archive entries.
func (p GPUPack) Validate() error {
	if !validPackName(p.Name) || (p.Kind != PackKindORTCore && p.Kind != PackKindORTPlugin) ||
		p.GOOS == "" || p.GOARCH == "" || p.Library == "" || filepath.Base(p.Library) != p.Library || len(p.Archives) == 0 {
		return fmt.Errorf("invalid GPU pack metadata for %q", p.Name)
	}
	for _, a := range p.Archives {
		if a.Name == "" || filepath.Base(a.Name) != a.Name || strings.ContainsAny(a.Name, "/\\:") ||
			a.URL == "" || a.Size <= 0 || !validPackDigest(a.Digest) {
			return fmt.Errorf("invalid GPU pack archive %q in %q", a.Name, p.Name)
		}
	}
	return nil
}

// PackAlias records an expected library symlink inside packs/<name>/ and its
// relative target filename in the same directory.
type PackAlias struct {
	Name   string `json:"name"`
	Target string `json:"target"`
}

// PackManifest records the pinned archive digests, verified extracted files,
// and expected library symlink aliases written atomically to
// packs/<name>/manifest.json after extraction.
type PackManifest struct {
	Schema         int         `json:"schema"`
	Pack           string      `json:"pack"`
	Kind           string      `json:"kind"`
	Library        string      `json:"library"`
	ArchiveDigests []string    `json:"archive_digests"`
	Files          []Asset     `json:"files"`
	Aliases        []PackAlias `json:"aliases,omitempty"`
}

func validPackName(name string) bool {
	if name == "" || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		return false
	}
	return !strings.HasPrefix(name, "-")
}

func validPackDigest(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size && value == strings.ToLower(value)
}

// GPUPackDir returns the installation directory for pack name beside bundle.
func GPUPackDir(bundle, name string) string {
	return filepath.Join(bundle, "packs", name)
}

// Pinned official upstream runtime packs for ONNX Runtime 1.32.0.
// Sources: NVIDIA PyPI (TensorRT RTX 0.5.1, Windows CUDA 13 libraries) and
// conda-forge (ONNX Runtime 1.32.0 CUDA 13.4 and Linux CUDA 13.4 libraries).
var gpuPacks = []GPUPack{
	{
		Name:    PackTensorRTRTX,
		Kind:    PackKindORTPlugin,
		GOOS:    "windows",
		GOARCH:  "amd64",
		Library: "onnxruntime_providers_nv_tensorrt_rtx.dll",
		Archives: []Asset{
			{
				Name:   "onnxruntime_ep_nv_tensorrt_rtx_cu13-0.5.1-py3-none-win_amd64.whl",
				URL:    "https://files.pythonhosted.org/packages/95/f0/9e95f800336a33d74161a2a03c5130928c1150d77a4438e759952bc6c5d1/onnxruntime_ep_nv_tensorrt_rtx_cu13-0.5.1-py3-none-win_amd64.whl",
				Digest: "0c07ab437d27711f92bd7caa57f7a23659d6e71124743ccfe5463f5cdc8c708a",
				Size:   104707587,
			},
		},
	},
	{
		Name:    PackTensorRTRTX,
		Kind:    PackKindORTPlugin,
		GOOS:    "linux",
		GOARCH:  "amd64",
		Library: "libonnxruntime_providers_nv_tensorrt_rtx.so",
		Archives: []Asset{
			{
				Name:   "onnxruntime_ep_nv_tensorrt_rtx_cu13-0.5.1-py3-none-manylinux_2_28_x86_64.whl",
				URL:    "https://files.pythonhosted.org/packages/f1/ea/0a3745665c0ee6ffda61120622a146936303a92a22e005216fa3dd02e0b4/onnxruntime_ep_nv_tensorrt_rtx_cu13-0.5.1-py3-none-manylinux_2_28_x86_64.whl",
				Digest: "bc3cc1e7bf58ccd6d7255eb15d61cac81c3e4517974bac025f9252bb8433bcee",
				Size:   151590866,
			},
		},
	},
	{
		Name:    PackTensorRTRTX,
		Kind:    PackKindORTPlugin,
		GOOS:    "linux",
		GOARCH:  "arm64",
		Library: "libonnxruntime_providers_nv_tensorrt_rtx.so",
		Archives: []Asset{
			{
				Name:   "onnxruntime_ep_nv_tensorrt_rtx_cu13-0.5.1-py3-none-manylinux_2_35_aarch64.whl",
				URL:    "https://files.pythonhosted.org/packages/65/01/9abf3a8fcd958a41b39ae31e3f65dad372f23eb6941bbce0835d8ef011d9/onnxruntime_ep_nv_tensorrt_rtx_cu13-0.5.1-py3-none-manylinux_2_35_aarch64.whl",
				Digest: "e6119dcfa3b49793bed3f7be542bfe3b8d55e68acf68b6e9af54e2d2e0c6badc",
				Size:   139743722,
			},
		},
	},
	{
		Name:    PackCUDA13,
		Kind:    PackKindORTCore,
		GOOS:    "linux",
		GOARCH:  "amd64",
		Library: "libonnxruntime.so.1.32.0",
		Archives: []Asset{
			{
				Name:   "onnxruntime-cpp-1.32.0-haf8d22d_200_cuda134.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-64/onnxruntime-cpp-1.32.0-haf8d22d_200_cuda134.conda",
				Digest: "8a5a4a8db2dfe878dd8027396984d0016d781af0f3cde13eaa931b45344b02d8",
				Size:   289114261,
			},
			{
				Name:   "libcudnn-9.29.0.40-ha4ef42a_0.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-64/libcudnn-9.29.0.40-ha4ef42a_0.conda",
				Digest: "5c009c7ce28bfb22f015a7e0b9e813f7040993e4507cbd190765ed7d6d4ead70",
				Size:   437935310,
			},
			{
				Name:   "libcublas-13.8.0.4-h393e864_1.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-64/libcublas-13.8.0.4-h393e864_1.conda",
				Digest: "3176b100f759ddc37c2b3a7a73b92ecfc9d2952200e25445a02077bee3651df8",
				Size:   412400113,
			},
			{
				Name:   "libcufft-12.4.0.43-hd2095e1_1.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-64/libcufft-12.4.0.43-hd2095e1_1.conda",
				Digest: "54069efd7f7b894981ccd2a4c1c7a1ef6cafc11e47fb01bd673968e6da40b6fc",
				Size:   128220308,
			},
			{
				Name:   "libcurand-10.4.4.72-h393e864_1.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-64/libcurand-10.4.4.72-h393e864_1.conda",
				Digest: "18bfcb09e37a742c11eabef1ccbfc0ce7ff3cc42ce8166f5d0eefec1f57d7a58",
				Size:   44159241,
			},
			{
				Name:   "libcusparse-12.8.6.72-hd2095e1_1.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-64/libcusparse-12.8.6.72-hd2095e1_1.conda",
				Digest: "47d43450a68839a900afb59d653f34095ffee80972bbde6e3a8b1cb5e05a699f",
				Size:   160079434,
			},
			{
				Name:   "cuda-nvrtc-13.4.92-hd2095e1_1.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-64/cuda-nvrtc-13.4.92-hd2095e1_1.conda",
				Digest: "57319804ae25e7912180761325ca7ae016c8d6b2e4bc8435ae32545ecc744d6d",
				Size:   40861730,
			},
			{
				Name:   "libnvjitlink-13.4.92-hd2095e1_1.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-64/libnvjitlink-13.4.92-hd2095e1_1.conda",
				Digest: "0505286a231e0f80ff9f594c4ff0ba2de64e894e14191447a28f11f04ea89eab",
				Size:   32432320,
			},
			{
				Name:   "cuda-cudart_linux-64-13.4.92-h9e77f9f_1.conda",
				URL:    "https://conda.anaconda.org/conda-forge/noarch/cuda-cudart_linux-64-13.4.92-h9e77f9f_1.conda",
				Digest: "33ff49906d42aa43847fd9b7fb139c064df3eb40dd10c85e0a84d224658d0bfc",
				Size:   209978,
			},
			{
				Name:   "libabseil-20260817.0-cxx17_hbb87c76_2.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-64/libabseil-20260817.0-cxx17_hbb87c76_2.conda",
				Digest: "478f0a05d1310dbf9e9a1887aeb482ebc0cb8fbe4ca9e206aec11479c0da89f9",
				Size:   1463775,
			},
			{
				Name:   "libprotobuf-7.35.1-h8a00109_4.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-64/libprotobuf-7.35.1-h8a00109_4.conda",
				Digest: "132df0c122cc211ad51a4622036a2a31e4751fcc3702d3663d95ae27f98f9ea7",
				Size:   3803872,
			},
			{
				Name:   "libre2-11-2026.12.08-h02ca46f_0.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-64/libre2-11-2026.12.08-h02ca46f_0.conda",
				Digest: "79a9ec0ea93564f2c03bca46e38bde97bdeccffebe8de767837a53bc7a33da25",
				Size:   210020,
			},
			{
				Name:   "libzlib-1.3.2-hc0fcb76_4.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-64/libzlib-1.3.2-hc0fcb76_4.conda",
				Digest: "0b0ff174da9faea7d76cbb844cc6bc566a1bb2ab7a03d1d4d2959ea984d247c3",
				Size:   64244,
			},
			{
				Name:   "libstdcxx-16.2.0-h934c35e_7.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-64/libstdcxx-16.2.0-h934c35e_7.conda",
				Digest: "fa7018298629fc429971fffd6ecba3d27a7b02e4e890d6a93ea01ffebe8cb745",
				Size:   6615436,
			},
			{
				Name:   "libgcc-16.2.0-ha9f2e26_7.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-64/libgcc-16.2.0-ha9f2e26_7.conda",
				Digest: "e031634c3a928f9594eba868bc46ef5230d6571a364a0c63215b06c4563bfcea",
				Size:   1058444,
			},
		},
	},
	{
		Name:    PackCUDA13,
		Kind:    PackKindORTCore,
		GOOS:    "linux",
		GOARCH:  "arm64",
		Library: "libonnxruntime.so.1.32.0",
		Archives: []Asset{
			{
				Name:   "onnxruntime-cpp-1.32.0-haa7498e_200_cuda134.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-aarch64/onnxruntime-cpp-1.32.0-haa7498e_200_cuda134.conda",
				Digest: "3fb8141e2c0ed3751eae63bef76b52043409af81da449420570948f8c4c155d7",
				Size:   285756586,
			},
			{
				Name:   "libcudnn-9.29.0.40-h1c8f569_0.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-aarch64/libcudnn-9.29.0.40-h1c8f569_0.conda",
				Digest: "d1cf21723ff0be4862d3b4b704d6c8b78fce14fa3ad33320e538b686d8a1138e",
				Size:   517533917,
			},
			{
				Name:   "libcublas-13.8.0.4-hc1d3098_1.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-aarch64/libcublas-13.8.0.4-hc1d3098_1.conda",
				Digest: "5515a4d03dfc1d5adfbdcc8a91ac8d787f2357d5bee11c9db5b2e86e80c449b4",
				Size:   527494792,
			},
			{
				Name:   "libcufft-12.4.0.43-hae6cbe8_1.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-aarch64/libcufft-12.4.0.43-hae6cbe8_1.conda",
				Digest: "92e869d0a20ef00c5225e43c9aaf11bc87a908c3e87348eaa98f93c727c0f6c4",
				Size:   128320431,
			},
			{
				Name:   "libcurand-10.4.4.72-hc1d3098_1.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-aarch64/libcurand-10.4.4.72-hc1d3098_1.conda",
				Digest: "0a2d9e585f856d9af38b789ea64bbfd11351203b324eb74a9e38260cadca93fc",
				Size:   44316871,
			},
			{
				Name:   "libcusparse-12.8.6.72-hae6cbe8_1.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-aarch64/libcusparse-12.8.6.72-hae6cbe8_1.conda",
				Digest: "d09ce8f8ceb7400e3f73e85485663820eb54ad7bda3dfc624fa6c5f7d0d86fba",
				Size:   176557191,
			},
			{
				Name:   "cuda-nvrtc-13.4.92-hae6cbe8_1.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-aarch64/cuda-nvrtc-13.4.92-hae6cbe8_1.conda",
				Digest: "c43853c59e2b6894489aae23a552e313e37687b3aca709e9d5f8ddb10b8e3554",
				Size:   39027767,
			},
			{
				Name:   "libnvjitlink-13.4.92-hae6cbe8_1.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-aarch64/libnvjitlink-13.4.92-hae6cbe8_1.conda",
				Digest: "4e41ac1c68f295b0383f23cc6e891129cc6fec9bddc0db1f546fe6d5052477f0",
				Size:   30911372,
			},
			{
				Name:   "cuda-cudart_linux-aarch64-13.4.92-hae6cbe8_1.conda",
				URL:    "https://conda.anaconda.org/conda-forge/noarch/cuda-cudart_linux-aarch64-13.4.92-hae6cbe8_1.conda",
				Digest: "d8057012693e22e398b1089652545a338e3d577ca90f090da5bb2c62f7d72d02",
				Size:   223994,
			},
			{
				Name:   "libabseil-20260817.0-cxx17_hf13fea9_2.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-aarch64/libabseil-20260817.0-cxx17_hf13fea9_2.conda",
				Digest: "14b222b4362c27980d85caa4750daadaaeecfc7d81f7f71d569f35f04e48f2bc",
				Size:   1506852,
			},
			{
				Name:   "libprotobuf-7.35.1-h17adcd6_4.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-aarch64/libprotobuf-7.35.1-h17adcd6_4.conda",
				Digest: "bba035df3b1f01ae3609487d55bc05e57e172ddc2565b890d4ae88d13872d6c7",
				Size:   3741180,
			},
			{
				Name:   "libre2-11-2026.12.08-h830d6c4_0.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-aarch64/libre2-11-2026.12.08-h830d6c4_0.conda",
				Digest: "50975a0a92c8b591e7631fc830f71b26bd2aa7a06d9cae6e10a6e334abe34d7c",
				Size:   211678,
			},
			{
				Name:   "libzlib-1.3.2-hef77f89_4.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-aarch64/libzlib-1.3.2-hef77f89_4.conda",
				Digest: "faeb5886b73b781af423464b431bdcf30aa2c59cda04f9861a7c404b5d1769bf",
				Size:   71996,
			},
			{
				Name:   "libstdcxx-16.2.0-hef695bb_7.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-aarch64/libstdcxx-16.2.0-hef695bb_7.conda",
				Digest: "b241a3acfa9cdb1359112864a1241225533c92642de3000d52ae65ef5d3a9786",
				Size:   6236630,
			},
			{
				Name:   "libgcc-16.2.0-h205dda4_7.conda",
				URL:    "https://conda.anaconda.org/conda-forge/linux-aarch64/libgcc-16.2.0-h205dda4_7.conda",
				Digest: "eae7a3449d5a3b5351c5427137c076cc3fc826645c7bfc42dc10772b783826f1",
				Size:   627793,
			},
		},
	},
	{
		Name:    PackCUDA13,
		Kind:    PackKindORTCore,
		GOOS:    "windows",
		GOARCH:  "amd64",
		Library: "onnxruntime_conda.dll",
		Archives: []Asset{
			{
				Name:   "onnxruntime-cpp-1.32.0-h1405654_200_cuda134.conda",
				URL:    "https://conda.anaconda.org/conda-forge/win-64/onnxruntime-cpp-1.32.0-h1405654_200_cuda134.conda",
				Digest: "f29fdc4e85c8255568691398b7d306a7e35ea499f03f631356338a2e61e30da5",
				Size:   225449557,
			},
			{
				Name:   "libabseil-20260817.0-cxx17_h45f70d9_2.conda",
				URL:    "https://conda.anaconda.org/conda-forge/win-64/libabseil-20260817.0-cxx17_h45f70d9_2.conda",
				Digest: "8b3476258cd86d111cc0f24b47f10235a461234addf70fd2c1b06a0ec43d48a4",
				Size:   2036759,
			},
			{
				Name:   "libprotobuf-7.35.1-h3f53d0f_4.conda",
				URL:    "https://conda.anaconda.org/conda-forge/win-64/libprotobuf-7.35.1-h3f53d0f_4.conda",
				Digest: "f088ebb9339d4f6c823a3ed0fba7da6094a505dadec6fdbe6f3ea3f134e6475c",
				Size:   7443312,
			},
			{
				Name:   "libre2-11-2026.12.08-haee1704_0.conda",
				URL:    "https://conda.anaconda.org/conda-forge/win-64/libre2-11-2026.12.08-haee1704_0.conda",
				Digest: "e3d3919be9aa2dbde3c3907775baa8f5f2ea245c34ace80f8a54ff980ae2a61c",
				Size:   265743,
			},
			{
				Name:   "libzlib-1.3.2-h6590445_4.conda",
				URL:    "https://conda.anaconda.org/conda-forge/win-64/libzlib-1.3.2-h6590445_4.conda",
				Digest: "49fabae8c6e54e79121eebd0e627f564c6680ae7b7c8bf8c49a604f3002a8a42",
				Size:   58893,
			},
			// NVIDIA CUDA 13 runtime libraries from PyPI on Windows.
			{
				Name:   "nvidia_cuda_runtime-13.5.76-py3-none-win_amd64.whl",
				URL:    "https://files.pythonhosted.org/packages/37/8c/a1a67a5279c74ee8c81645b7525f20fe9a7470015d5af6c6a0146a9b6977/nvidia_cuda_runtime-13.5.76-py3-none-win_amd64.whl",
				Digest: "424d690b162ede9cfca058fb9f48a195d34cd67a424040a75fceb467b5caf9c8",
				Size:   2799982,
			},
			{
				Name:   "nvidia_cublas-13.11.0.59-py3-none-win_amd64.whl",
				URL:    "https://files.pythonhosted.org/packages/a9/c8/1cffcc871945b15f841dc38b0667cc9c47581e355765f6a334e5718bdf5f/nvidia_cublas-13.11.0.59-py3-none-win_amd64.whl",
				Digest: "d588500dea1bbb55139862456cfb9d869c984ffd408a28f04351a47f19eec3b0",
				Size:   382714188,
			},
			{
				Name:   "nvidia_cufft-12.5.0.65-py3-none-win_amd64.whl",
				URL:    "https://files.pythonhosted.org/packages/29/cc/bcf51cdb1086e551c63af58ec0cd2d2bdf97c1e7319f7f751ef7cd028375/nvidia_cufft-12.5.0.65-py3-none-win_amd64.whl",
				Digest: "4c14de5c90208d5d50c1e2edaa2be6777d9bc7938974a55add94606c0ce20ef7",
				Size:   165610015,
			},
			{
				Name:   "nvidia_curand-10.4.5.76-py3-none-win_amd64.whl",
				URL:    "https://files.pythonhosted.org/packages/49/96/71bef818c70455998976d4d45e1d270e1d231e65fa849c681564600ec2fd/nvidia_curand-10.4.5.76-py3-none-win_amd64.whl",
				Digest: "8f74e097b9e3670f5caebf6fe244e89966bbbfb8c1b622da87f0be1b5e9adf1a",
				Size:   77153122,
			},
			{
				Name:   "nvidia_cusparse-12.9.8.2-py3-none-win_amd64.whl",
				URL:    "https://files.pythonhosted.org/packages/77/b4/5dc0604a53ada85b238f7dc68f0a7157d4d409c40659809245df7689b065/nvidia_cusparse-12.9.8.2-py3-none-win_amd64.whl",
				Digest: "aadc278564bdf0b1fec3fac1edc348eb536135f4644190e4bb29a91f8010ab0a",
				Size:   126743421,
			},
			{
				Name:   "nvidia_cuda_nvrtc-13.5.79-py3-none-win_amd64.whl",
				URL:    "https://files.pythonhosted.org/packages/9c/ee/fe8d7ad2c5b1622f468679ac61f2d45e046c93e9c53db5a22e8049ce1a02/nvidia_cuda_nvrtc-13.5.79-py3-none-win_amd64.whl",
				Digest: "2c0103d6359b7e4cc772545e61cc0e0c7eb2cc5c20065bd6439293f20eea969f",
				Size:   50215425,
			},
			{
				Name:   "nvidia_nvjitlink-13.5.79-py3-none-win_amd64.whl",
				URL:    "https://files.pythonhosted.org/packages/8c/e0/386cbba6ed9cf24475c44c4e85275c5e3c07fdc7a398c5dc6468cacadb39/nvidia_nvjitlink-13.5.79-py3-none-win_amd64.whl",
				Digest: "999db16f69b485ca0ce1c81fbdd28a308137662d8f6585790ab75b49510c83b8",
				Size:   42267627,
			},
			{
				Name:   "nvidia_cudnn_cu13-9.29.0.40-py3-none-win_amd64.whl",
				URL:    "https://files.pythonhosted.org/packages/72/1f/be49a32a69014d8fb1d11542928deb9bb23c187c8164a3b4d091d33986a4/nvidia_cudnn_cu13-9.29.0.40-py3-none-win_amd64.whl",
				Digest: "62d58751d449331dd064c94935a8c89b39c8812b27c10b793e1c457f7a87b0c5",
				Size:   408467699,
			},
		},
	},
}

// GPUPacks returns a copy of all pinned GPU runtime packs.
func GPUPacks() []GPUPack {
	out := make([]GPUPack, len(gpuPacks))
	for i, p := range gpuPacks {
		p.Archives = slices.Clone(p.Archives)
		out[i] = p
	}
	return out
}

// GPUPackByName looks up the pinned pack for name, goos, and goarch.
func GPUPackByName(name, goos, goarch string) (GPUPack, bool) {
	for _, p := range gpuPacks {
		if p.Name == name && p.GOOS == goos && p.GOARCH == goarch {
			p.Archives = slices.Clone(p.Archives)
			return p, true
		}
	}
	return GPUPack{}, false
}

// PacksForProbe selects the on-demand GPU pack needed for the factual host
// hardware in report. Bare-metal RTX (CC 8.6, 8.9, 12+) downloads only the
// TensorRT RTX plugin pack and skips the ~1.5 GB CUDA pack; datacenter/older
// NVIDIA cards and WSL2 download the CUDA 13.4 pack.
func PacksForProbe(report embedgpu.Report) []GPUPack {
	if report.NVIDIA.CUDADriver < 13000 {
		return nil
	}
	if report.NVIDIA.Driver != "" && embedgpu.CompareVersion(report.NVIDIA.Driver, "580") < 0 {
		return nil
	}
	var wantRTX, wantCUDA bool
	for _, dev := range report.NVIDIA.Devices {
		cc, ok := embedgpu.Capability(dev.CC)
		if !ok || cc < 75 {
			continue
		}
		wantCUDA = true
		if !report.NVIDIA.WSL && !dev.TCC && (cc == 86 || cc == 89 || cc >= 120) {
			wantRTX = true
		}
	}
	if wantRTX {
		if p, ok := GPUPackByName(PackTensorRTRTX, report.GOOS, report.GOARCH); ok {
			return []GPUPack{p}
		}
	}
	if wantCUDA {
		if p, ok := GPUPackByName(PackCUDA13, report.GOOS, report.GOARCH); ok {
			return []GPUPack{p}
		}
	}
	return nil
}

// PackInstalled reports whether pack is already extracted beside bundle with
// matching pinned archive digests. With verifyContent, every extracted file's
// SHA-256 is verified on disk.
func PackInstalled(bundle string, pack GPUPack, verifyContent bool) (bool, error) {
	_, err := verifyPack(bundle, pack, verifyContent)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, errPackVerification) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

var errPackVerification = errors.New("GPU pack verification failed")

// VerifyPack validates packs/<name>/manifest.json against the pinned pack
// archive digests and checks every extracted file's SHA-256 before use,
// returning the absolute path to pack.Library.
func VerifyPack(bundle string, pack GPUPack) (string, error) {
	return verifyPack(bundle, pack, true)
}

func verifyPack(bundle string, pack GPUPack, verifyContent bool) (string, error) {
	if err := pack.Validate(); err != nil {
		return "", err
	}
	packDir := GPUPackDir(bundle, pack.Name)
	raw, err := os.ReadFile(filepath.Join(packDir, packManifestName))
	if err != nil {
		return "", err
	}
	var manifest PackManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return "", fmt.Errorf("%w: %w", errPackVerification, err)
	}
	if manifest.Schema != packManifestSchema || manifest.Pack != pack.Name ||
		manifest.Kind != pack.Kind || manifest.Library != pack.Library ||
		!slices.Equal(manifest.ArchiveDigests, pack.ArchiveDigests()) || len(manifest.Files) == 0 {
		return "", fmt.Errorf("%w: manifest mismatch for %s", errPackVerification, pack.Name)
	}
	hasLibrary := false
	fileSet := make(map[string]struct{}, len(manifest.Files))
	for _, f := range manifest.Files {
		if f.Name == "" || filepath.Base(f.Name) != f.Name || strings.ContainsAny(f.Name, "/\\:") ||
			f.Size <= 0 || !validPackDigest(f.Digest) {
			return "", fmt.Errorf("%w: invalid manifest entry %q", errPackVerification, f.Name)
		}
		fileSet[f.Name] = struct{}{}
		if f.Name == pack.Library {
			hasLibrary = true
		}
	}
	if !hasLibrary {
		return "", fmt.Errorf("%w: primary library %s missing from manifest", errPackVerification, pack.Library)
	}
	if err := validateManifestAliases(manifest.Aliases, fileSet); err != nil {
		return "", err
	}
	missing, err := MissingModel(packDir, manifest.Files, verifyContent)
	if err != nil {
		return "", err
	}
	if len(missing) != 0 {
		return "", fmt.Errorf("%w: %s is missing or corrupt", errPackVerification, missing[0].Name)
	}
	if err := verifyPackAliases(packDir, manifest.Aliases); err != nil {
		return "", err
	}
	return filepath.Join(packDir, pack.Library), nil
}

func validManifestEntryName(name string) bool {
	return name != "" && name != "." && name != ".." && filepath.Base(name) == name && !strings.ContainsAny(name, "/\\:")
}

func validateManifestAliases(aliases []PackAlias, files map[string]struct{}) error {
	if len(aliases) == 0 {
		return nil
	}
	targets := make(map[string]string, len(aliases))
	for _, a := range aliases {
		if !validManifestEntryName(a.Name) || !validManifestEntryName(a.Target) || a.Name == a.Target {
			return fmt.Errorf("%w: invalid manifest alias %q -> %q", errPackVerification, a.Name, a.Target)
		}
		if _, isFile := files[a.Name]; isFile {
			return fmt.Errorf("%w: alias %q conflicts with regular file", errPackVerification, a.Name)
		}
		if _, dup := targets[a.Name]; dup {
			return fmt.Errorf("%w: duplicate manifest alias %q", errPackVerification, a.Name)
		}
		targets[a.Name] = a.Target
	}
	for name := range targets {
		if !aliasResolvesToFile(name, targets, files) {
			return fmt.Errorf("%w: alias %q does not resolve to a manifest file", errPackVerification, name)
		}
	}
	return nil
}

func aliasResolvesToFile(name string, aliases map[string]string, files map[string]struct{}) bool {
	cur := name
	seen := make(map[string]struct{})
	for {
		if _, dup := seen[cur]; dup {
			return false
		}
		seen[cur] = struct{}{}
		next, isAlias := aliases[cur]
		if !isAlias {
			_, isFile := files[cur]
			return isFile
		}
		cur = next
	}
}

func verifyPackAliases(packDir string, aliases []PackAlias) error {
	for _, a := range aliases {
		aliasPath := filepath.Join(packDir, a.Name)
		linfo, err := os.Lstat(aliasPath)
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: alias %s is missing", errPackVerification, a.Name)
		}
		if err != nil {
			return err
		}
		if linfo.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("%w: alias %s is not a symlink", errPackVerification, a.Name)
		}
		target, err := os.Readlink(aliasPath)
		if err != nil {
			return err
		}
		if target != a.Target {
			return fmt.Errorf("%w: alias %s points to %q, want %q", errPackVerification, a.Name, target, a.Target)
		}
		info, err := os.Stat(aliasPath)
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: alias %s is dangling", errPackVerification, a.Name)
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: alias %s target is not a regular file", errPackVerification, a.Name)
		}
	}
	return nil
}

// DownloadAndExtractPack atomically downloads every pinned archive in pack
// (verifying exact size and SHA-256 via atomicfile before rename), extracts
// native shared libraries into a staging directory, writes a verified
// manifest.json, and atomically publishes into packs/<name>/ beside bundle.
func DownloadAndExtractPack(ctx context.Context, client *http.Client, bundle, stage string, pack GPUPack, progress io.Writer) error {
	return downloadAndExtractPack(ctx, client, bundle, stage, pack, progress, nil)
}

func downloadAndExtractPack(
	ctx context.Context,
	client *http.Client,
	bundle, stage string,
	pack GPUPack,
	progress io.Writer,
	wrapExtract func(io.Reader) io.Reader,
) error {
	if err := pack.Validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := VerifyPack(bundle, pack); err == nil {
		return nil
	}
	downloadDir := filepath.Join(stage, "pack-dl-"+pack.Name)
	if err := os.MkdirAll(downloadDir, 0o700); err != nil {
		return err
	}
	extractDir := filepath.Join(stage, "pack-out-"+pack.Name)
	if err := os.MkdirAll(extractDir, 0o700); err != nil {
		return err
	}
	extracted := make(map[string]Asset)
	aliases := make(map[string]string)
	for _, archive := range pack.Archives {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := DownloadAsset(ctx, client, downloadDir, archive, progress, atomicfile.WithStagingDir(stage)); err != nil {
			return fmt.Errorf("download pack %s: %w", pack.Name, err)
		}
		archivePath := filepath.Join(downloadDir, archive.Name)
		if err := extractPackArchive(ctx, archivePath, extractDir, pack.GOOS, extracted, aliases, wrapExtract); err != nil {
			return fmt.Errorf("extract pack %s (%s): %w", pack.Name, archive.Name, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := extracted[pack.Library]; !ok {
		return fmt.Errorf("pack %s archives did not produce %s", pack.Name, pack.Library)
	}
	files := make([]Asset, 0, len(extracted))
	fileSet := make(map[string]struct{}, len(extracted))
	for _, a := range extracted {
		files = append(files, a)
		fileSet[a.Name] = struct{}{}
	}
	slices.SortFunc(files, func(a, b Asset) int { return strings.Compare(a.Name, b.Name) })
	var aliasList []PackAlias
	for name, target := range aliases {
		if !aliasResolvesToFile(name, aliases, fileSet) {
			_ = os.Remove(filepath.Join(extractDir, name))
			continue
		}
		aliasList = append(aliasList, PackAlias{Name: name, Target: target})
	}
	slices.SortFunc(aliasList, func(a, b PackAlias) int { return strings.Compare(a.Name, b.Name) })
	manifest := PackManifest{
		Schema:         packManifestSchema,
		Pack:           pack.Name,
		Kind:           pack.Kind,
		Library:        pack.Library,
		ArchiveDigests: pack.ArchiveDigests(),
		Files:          files,
		Aliases:        aliasList,
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := atomicfile.WriteFile(filepath.Join(extractDir, packManifestName), manifestBytes, atomicfile.WithPrivate()); err != nil {
		return err
	}
	dest := GPUPackDir(bundle, pack.Name)
	return publishPackDir(ctx, bundle, extractDir, dest, pack)
}

func publishPackDir(ctx context.Context, bundle, extractDir, dest string, pack GPUPack) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	packsDir := filepath.Dir(dest)
	if err := os.MkdirAll(packsDir, 0o700); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, statErr := os.Lstat(dest)
	if errors.Is(statErr, os.ErrNotExist) {
		return renamebusy.Replace(extractDir, dest, renamebusy.DefaultTimeout)
	}
	if statErr != nil {
		return statErr
	}
	// Retain an already verified pack untouched.
	if _, err := VerifyPack(bundle, pack); err == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Move the existing directory aside into a fresh backup slot in the same
	// parent directory so renaming works on both Unix and Windows (neither
	// replaces a nonempty target directory) and remains recoverable on failure.
	backupParent, err := os.MkdirTemp(packsDir, ".backup-"+pack.Name+"-*")
	if err != nil {
		return err
	}
	backup := filepath.Join(backupParent, pack.Name)
	if err := renamebusy.Replace(dest, backup, renamebusy.DefaultTimeout); err != nil {
		_ = os.RemoveAll(backupParent)
		return err
	}
	if err := renamebusy.Replace(extractDir, dest, renamebusy.DefaultTimeout); err != nil {
		restoreErr := renamebusy.Replace(backup, dest, renamebusy.DefaultTimeout)
		if restoreErr == nil {
			_ = os.RemoveAll(backupParent)
		}
		return errors.Join(err, restoreErr)
	}
	_ = os.RemoveAll(backupParent)
	return nil
}

func extractPackArchive(ctx context.Context, archivePath, destDir, goos string, extracted map[string]Asset, aliases map[string]string, wrap func(io.Reader) io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch {
	case strings.HasSuffix(archivePath, ".whl") || strings.HasSuffix(archivePath, ".zip"):
		return extractWheelArchive(ctx, archivePath, destDir, goos, extracted, aliases, wrap)
	case strings.HasSuffix(archivePath, ".conda"):
		return extractCondaArchive(ctx, archivePath, destDir, goos, extracted, aliases, wrap)
	default:
		return fmt.Errorf("unsupported pack archive format %q", filepath.Base(archivePath))
	}
}

func isNativeLibName(name, goos string) bool {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\:") {
		return false
	}
	if goos == "windows" {
		return strings.HasSuffix(strings.ToLower(name), ".dll")
	}
	return strings.HasSuffix(name, ".so") || strings.Contains(name, ".so.")
}

func extractWheelArchive(ctx context.Context, archivePath, destDir, goos string, extracted map[string]Asset, aliases map[string]string, wrap func(io.Reader) io.Reader) error {
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer reader.Close()
	for _, f := range reader.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.FileInfo().IsDir() || f.Mode()&os.ModeSymlink != 0 {
			continue
		}
		base := path.Base(f.Name)
		if !isNativeLibName(base, goos) {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		var src io.Reader = rc
		if wrap != nil {
			src = wrap(src)
		}
		asset, err := writeVerifiedLib(ctx, src, filepath.Join(destDir, base), base)
		closeErr := rc.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		extracted[base] = asset
		delete(aliases, base)
		if goos == "linux" {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := createSONAMEAlias(destDir, base, extracted, aliases); err != nil {
				return err
			}
		}
	}
	return nil
}

func extractCondaArchive(ctx context.Context, archivePath, destDir, goos string, extracted map[string]Asset, aliases map[string]string, wrap func(io.Reader) io.Reader) error {
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer reader.Close()
	var foundPkg bool
	for _, f := range reader.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !strings.HasPrefix(f.Name, "pkg-") || !strings.HasSuffix(f.Name, ".tar.zst") {
			continue
		}
		foundPkg = true
		rc, err := f.Open()
		if err != nil {
			return err
		}
		var src io.Reader = rc
		if wrap != nil {
			src = wrap(src)
		}
		err = extractTarZst(ctx, src, destDir, goos, extracted, aliases)
		closeErr := rc.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	if !foundPkg {
		return errors.New("conda archive has no pkg-*.tar.zst payload")
	}
	return nil
}

func extractTarZst(ctx context.Context, r io.Reader, destDir, goos string, extracted map[string]Asset, aliases map[string]string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dec, err := zstd.NewReader(contextReader{ctx: ctx, r: r})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	defer dec.Close()
	tr := tar.NewReader(dec)
	type pendingLink struct{ link, target string }
	var links []pendingLink
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			break
		}
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}
		base := path.Base(hdr.Name)
		if !isNativeLibName(base, goos) {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeReg:
			asset, err := writeVerifiedLib(ctx, tr, filepath.Join(destDir, base), base)
			if err != nil {
				return err
			}
			extracted[base] = asset
			delete(aliases, base)
		case tar.TypeSymlink:
			if goos != "windows" {
				target := path.Base(hdr.Linkname)
				if isNativeLibName(target, goos) && target != base {
					links = append(links, pendingLink{link: base, target: target})
				}
			}
		}
	}
	for _, l := range links {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, isFile := extracted[l.link]; isFile {
			continue
		}
		linkPath := filepath.Join(destDir, l.link)
		_ = os.Remove(linkPath)
		if err := os.Symlink(l.target, linkPath); err != nil {
			return err
		}
		aliases[l.link] = l.target
	}
	return nil
}

// createSONAMEAlias creates a libfoo.so.<major> symlink for versioned Linux
// libraries extracted from Python wheels (which cannot store symlinks) and
// records it in aliases so VerifyPack checks it on disk.
func createSONAMEAlias(destDir, name string, extracted map[string]Asset, aliases map[string]string) error {
	prefix, rest, ok := strings.Cut(name, ".so.")
	if !ok {
		return nil
	}
	major, _, hasMinor := strings.Cut(rest, ".")
	if !hasMinor || major == "" {
		return nil
	}
	alias := prefix + ".so." + major
	if alias == name {
		return nil
	}
	if _, isFile := extracted[alias]; isFile {
		return nil
	}
	if _, exists := aliases[alias]; exists {
		return nil
	}
	aliasPath := filepath.Join(destDir, alias)
	if _, err := os.Lstat(aliasPath); err == nil {
		return nil
	}
	if err := os.Symlink(name, aliasPath); err != nil {
		return err
	}
	aliases[alias] = name
	return nil
}

// contextReader checks ctx before and after each read so pack decompression,
// copying, and hashing stop promptly on cancellation.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.r.Read(p)
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return 0, ctxErr
	}
	return n, err
}

func writeVerifiedLib(ctx context.Context, r io.Reader, dst, name string) (Asset, error) {
	if err := ctx.Err(); err != nil {
		return Asset{}, err
	}
	file, err := atomicfile.Create(dst, atomicfile.WithPrivate())
	if err != nil {
		return Asset{}, err
	}
	defer func() { _ = file.Abort() }()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(file, hash), contextReader{ctx: ctx, r: r})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Asset{}, ctxErr
		}
		return Asset{}, err
	}
	if n == 0 {
		return Asset{}, fmt.Errorf("empty native library %s", name)
	}
	if err := ctx.Err(); err != nil {
		return Asset{}, err
	}
	if err := file.Commit(); err != nil {
		return Asset{}, err
	}
	return Asset{
		Name:   name,
		Size:   n,
		Digest: hex.EncodeToString(hash.Sum(nil)),
	}, nil
}
