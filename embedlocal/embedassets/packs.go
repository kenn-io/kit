package embedassets

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/embedlocal/embedgpu"
	"go.kenn.io/kit/fslink"
	"go.kenn.io/kit/fsname"
	"go.kenn.io/kit/internal/contextio"
	"go.kenn.io/kit/internal/renamebusy"
	"go.kenn.io/kit/safefileio"
)

// Pack kinds distinguish ONNX Runtime execution provider plugins from ggml
// backend packs loaded into the base llama.cpp runtime.
const (
	PackKindORTPlugin    = "ort-plugin"
	PackKindLlamaBackend = "llama-backend"

	PackTensorRTRTX = "nvidia-trtrtx"
	PackLlamaCUDA   = "llama-cuda"

	// llamaRelease must match llama_release in Kennembed's .github/scripts/stage-onnx.py so
	// the on-demand ggml-cuda backend stays ABI-compatible with the base
	// archive's libggml-base.
	llamaRelease = "b13171"
	llamaURLBase = "https://github.com/ggml-org/llama.cpp/releases/download/" + llamaRelease + "/"

	packManifestSchema = 1
	packManifestName   = "manifest.json"
)

// GPUPack describes an on-demand GPU runtime pack downloaded directly from
// official upstream releases (NVIDIA PyPI and ggml-org/llama.cpp) into
// packs/<name>/ beside the kennembed binary.
type GPUPack struct {
	Name         string
	Kind         string
	GOOS         string
	GOARCH       string
	Library      string
	ExtractFiles []string
	Archives     []Asset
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
	if !validPackName(p.Name) || (p.Kind != PackKindORTPlugin && p.Kind != PackKindLlamaBackend) ||
		p.GOOS == "" || p.GOARCH == "" || !validPackFileName(p.Library) || len(p.Archives) == 0 {
		return fmt.Errorf("invalid GPU pack metadata for %q", p.Name)
	}
	if len(p.ExtractFiles) > 0 {
		seen := make(map[string]struct{}, len(p.ExtractFiles))
		for _, f := range p.ExtractFiles {
			if !validPackFileName(f) {
				return fmt.Errorf("invalid GPU pack extract file %q in %q", f, p.Name)
			}
			if _, dup := seen[f]; dup {
				return fmt.Errorf("duplicate GPU pack extract file %q in %q", f, p.Name)
			}
			seen[f] = struct{}{}
		}
		if _, ok := seen[p.Library]; !ok {
			return fmt.Errorf("GPU pack primary library %q missing from extract list in %q", p.Library, p.Name)
		}
	}
	for _, a := range p.Archives {
		if !validPackFileName(a.Name) || a.URL == "" || a.Size <= 0 || !validPackDigest(a.Digest) {
			return fmt.Errorf("invalid GPU pack archive %q in %q", a.Name, p.Name)
		}
	}
	return nil
}

// PackManifest records the pinned archive digests and verified extracted files
// written atomically to packs/<name>/manifest.json after extraction.
type PackManifest struct {
	Schema         int      `json:"schema"`
	Pack           string   `json:"pack"`
	Kind           string   `json:"kind"`
	Library        string   `json:"library"`
	ArchiveDigests []string `json:"archive_digests"`
	Files          []Asset  `json:"files"`
}

func validPackName(name string) bool {
	if name == "" || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		return false
	}
	return !strings.HasPrefix(name, "-") && fsname.Check(name) == nil
}

func validPackFileName(name string) bool {
	return fsname.Check(name) == nil
}

func validPackDigest(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size && value == strings.ToLower(value)
}

// GPUPackDir returns the installation directory for pack name beside bundle.
func GPUPackDir(bundle, name string) string {
	return filepath.Join(bundle, "packs", name)
}

// Pinned official upstream GPU runtime packs.
// Sources: NVIDIA PyPI (TensorRT RTX 0.5.1 plugin for ONNX Runtime 1.32.0) and
// ggml-org/llama.cpp release b13171 (ggml-cuda backend plus CUDA runtime).
//
// Linux x64 pins CUDA 12.8 so PTX-only datacenter and Turing cards (T4, RTX 20,
// A100, H100, B200, B300) run on R570+ drivers instead of requiring R620, while
// retaining native cubins for RTX 30/40/50 (including WSL2). Linux arm64 and
// Windows x64 pin CUDA 13.5 (the only arm64 CUDA build in b13171, and on
// Windows avoiding the March 2024 CUDA 12.4 build that predates Blackwell).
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
		Name:         PackLlamaCUDA,
		Kind:         PackKindLlamaBackend,
		GOOS:         "linux",
		GOARCH:       "amd64",
		Library:      "libggml-cuda.so",
		ExtractFiles: []string{"libggml-cuda.so", "libcudart.so.12", "libcublas.so.12", "libcublasLt.so.12"},
		Archives: []Asset{
			{
				Name:   "llama-" + llamaRelease + "-bin-ubuntu-cuda-12.8-x64.tar.gz",
				URL:    llamaURLBase + "llama-" + llamaRelease + "-bin-ubuntu-cuda-12.8-x64.tar.gz",
				Digest: "cf3216ad10c759152cefae78fd99ed06c3463a0fbe0ca90d03acf237cf666742",
				Size:   231041958,
			},
			{
				Name:   "cudart-llama-" + llamaRelease + "-bin-ubuntu-cuda-12.8-x64.tar.gz",
				URL:    llamaURLBase + "cudart-llama-" + llamaRelease + "-bin-ubuntu-cuda-12.8-x64.tar.gz",
				Digest: "ae71fc04fd352174d58f64280ffec8fef0b082e78abab54cf32b711581878699",
				Size:   594373580,
			},
		},
	},
	{
		Name:         PackLlamaCUDA,
		Kind:         PackKindLlamaBackend,
		GOOS:         "linux",
		GOARCH:       "arm64",
		Library:      "libggml-cuda.so",
		ExtractFiles: []string{"libggml-cuda.so", "libcudart.so.13", "libcublas.so.13", "libcublasLt.so.13"},
		Archives: []Asset{
			{
				Name:   "llama-" + llamaRelease + "-bin-ubuntu-cuda-13.5-arm64.tar.gz",
				URL:    llamaURLBase + "llama-" + llamaRelease + "-bin-ubuntu-cuda-13.5-arm64.tar.gz",
				Digest: "8d541a7fdb7d6fc4eda2a460a8b0caadf6739deabe4e6e7b949bdb6127404932",
				Size:   229930218,
			},
			{
				Name:   "cudart-llama-" + llamaRelease + "-bin-ubuntu-cuda-13.5-arm64.tar.gz",
				URL:    llamaURLBase + "cudart-llama-" + llamaRelease + "-bin-ubuntu-cuda-13.5-arm64.tar.gz",
				Digest: "ec5da12a4374a722bf03e002b48301eee1c59d754bf90e0493ffd70049a89101",
				Size:   559873939,
			},
		},
	},
	{
		Name:         PackLlamaCUDA,
		Kind:         PackKindLlamaBackend,
		GOOS:         "windows",
		GOARCH:       "amd64",
		Library:      "ggml-cuda.dll",
		ExtractFiles: []string{"ggml-cuda.dll", "cudart64_13.dll", "cublas64_13.dll", "cublasLt64_13.dll"},
		Archives: []Asset{
			{
				Name:   "llama-" + llamaRelease + "-bin-win-cuda-13.5-x64.zip",
				URL:    llamaURLBase + "llama-" + llamaRelease + "-bin-win-cuda-13.5-x64.zip",
				Digest: "a3dda258640781774c571ad944708a854f8058970c5a64494c8e9af7d13b106a",
				Size:   236039904,
			},
			{
				Name:   "cudart-llama-bin-win-cuda-13.5-x64.zip",
				URL:    llamaURLBase + "cudart-llama-bin-win-cuda-13.5-x64.zip",
				Digest: "c2bf4cc202bfbaaa7a0b75f5082457c3811326947bb216059b72839d844e9cba",
				Size:   426314199,
			},
		},
	},
}

// GPUPacks returns a copy of all pinned GPU runtime packs.
func GPUPacks() []GPUPack {
	out := make([]GPUPack, len(gpuPacks))
	for i, p := range gpuPacks {
		p.ExtractFiles = slices.Clone(p.ExtractFiles)
		p.Archives = slices.Clone(p.Archives)
		out[i] = p
	}
	return out
}

// GPUPackByName looks up the pinned pack for name, goos, and goarch.
func GPUPackByName(name, goos, goarch string) (GPUPack, bool) {
	for _, p := range gpuPacks {
		if p.Name == name && p.GOOS == goos && p.GOARCH == goarch {
			p.ExtractFiles = slices.Clone(p.ExtractFiles)
			p.Archives = slices.Clone(p.Archives)
			return p, true
		}
	}
	return GPUPack{}, false
}

func nvidiaDriverAtLeast(n embedgpu.NVIDIA, minCUDA int, minDriver string) bool {
	if n.CUDADriver < minCUDA {
		return false
	}
	if n.Driver != "" && embedgpu.CompareVersion(n.Driver, minDriver) < 0 {
		return false
	}
	return true
}

// SupportsTensorRTRTX reports whether the host hardware in report can run the
// NVIDIA TensorRT RTX execution provider plugin: bare-metal Windows amd64 or
// Linux amd64/arm64 with a CUDA 13 driver (580+) and a non-TCC CC 8.6, 8.9, or
// 12.0+ GPU.
func SupportsTensorRTRTX(report embedgpu.Report) bool {
	if _, ok := GPUPackByName(PackTensorRTRTX, report.GOOS, report.GOARCH); !ok {
		return false
	}
	if report.NVIDIA.WSL || !nvidiaDriverAtLeast(report.NVIDIA, 13000, "580") {
		return false
	}
	for _, dev := range report.NVIDIA.Devices {
		if dev.TCC {
			continue
		}
		cc, ok := embedgpu.Capability(dev.CC)
		if ok && (cc == 86 || cc == 89 || cc >= 120) {
			return true
		}
	}
	return false
}

// SupportsLlamaCUDA reports whether the host hardware in report can run the
// pinned llama.cpp CUDA backend pack for report's platform.
//
// It evaluates only CUDA ordinal 0 (report.NVIDIA.Devices[0] with Index == 0),
// matching the first CUDA device ggml-cuda enumerates and llamaAPI.selectGPU
// selects at runtime.
//
// CUDA minor-version compatibility covers precompiled cubins (SASS) down to the
// toolkit's major driver floor, whereas PTX JIT compilation requires a driver
// new enough for the toolkit that generated the PTX:
//   - linux/amd64 (CUDA 12.8): cubins for CC 8.6, 8.9, 12.0 need CUDA 12.0
//     (driver 525+); PTX for other CC 7.5+ cards (T4, RTX 20, A100, H100, B200,
//     B300) needs CUDA 12.8 (driver 570+).
//   - linux/arm64 and windows/amd64 (CUDA 13.5): cubins for CC 8.6, 8.9, 10.3,
//     12.0, 12.1 need CUDA 13.0 (driver 580+); PTX for other CC 7.5+ cards (T4,
//     RTX 20, A100, H100, GH200, B200) needs CUDA 13.5 (driver 620+).
func SupportsLlamaCUDA(report embedgpu.Report) bool {
	if _, ok := GPUPackByName(PackLlamaCUDA, report.GOOS, report.GOARCH); !ok {
		return false
	}
	if len(report.NVIDIA.Devices) == 0 {
		return false
	}
	dev := report.NVIDIA.Devices[0]
	if dev.Index != 0 {
		return false
	}
	cc, ok := embedgpu.Capability(dev.CC)
	if !ok || cc < 75 {
		return false
	}
	return llamaCUDADeviceSupported(report.GOOS, report.GOARCH, report.NVIDIA, cc)
}

// SupportsLlamaCUDAByDriver checks eligibility when only the driver version is known.
func SupportsLlamaCUDAByDriver(report embedgpu.Report) bool {
	report.NVIDIA.Driver = strings.TrimSpace(report.NVIDIA.Driver)
	for part := range strings.SplitSeq(report.NVIDIA.Driver, ".") {
		if _, err := strconv.ParseUint(part, 10, 32); err != nil {
			return false
		}
	}
	report.NVIDIA.CUDADriver = math.MaxInt
	return SupportsLlamaCUDA(report)
}

func llamaCUDADeviceSupported(goos, goarch string, nvidia embedgpu.NVIDIA, cc int) bool {
	if goos == "linux" && goarch == "amd64" {
		if cc == 86 || cc == 89 || cc == 120 {
			return nvidiaDriverAtLeast(nvidia, 12000, "525")
		}
		return nvidiaDriverAtLeast(nvidia, 12080, "570")
	}
	if cc == 86 || cc == 89 || cc == 103 || cc == 120 || cc == 121 {
		return nvidiaDriverAtLeast(nvidia, 13000, "580")
	}
	return nvidiaDriverAtLeast(nvidia, 13050, "620")
}

// PacksForProbe selects the on-demand GPU packs supported by the factual host
// hardware in report. Every eligible NVIDIA GPU (RTX included) uses llama-cuda
// for text; bare-metal RTX (CC 8.6, 8.9, 12+) also uses TensorRT RTX for faces.
func PacksForProbe(report embedgpu.Report) []GPUPack {
	var packs []GPUPack
	if SupportsLlamaCUDA(report) {
		if p, ok := GPUPackByName(PackLlamaCUDA, report.GOOS, report.GOARCH); ok {
			packs = append(packs, p)
		}
	}
	if SupportsTensorRTRTX(report) {
		if p, ok := GPUPackByName(PackTensorRTRTX, report.GOOS, report.GOARCH); ok {
			packs = append(packs, p)
		}
	}
	return packs
}

// PacksForModel selects the on-demand GPU packs useful to model on the factual
// host hardware in report. Face models use only TensorRT RTX on bare-metal RTX;
// text models use llama-cuda on all eligible NVIDIA GPUs (RTX included).
func PacksForModel(model string, report embedgpu.Report) []GPUPack {
	if model == TinyOCRModel {
		return nil
	}
	if IsFaceModel(model) {
		if SupportsTensorRTRTX(report) {
			if p, ok := GPUPackByName(PackTensorRTRTX, report.GOOS, report.GOARCH); ok {
				return []GPUPack{p}
			}
		}
		return nil
	}
	if SupportsLlamaCUDA(report) {
		if p, ok := GPUPackByName(PackLlamaCUDA, report.GOOS, report.GOARCH); ok {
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
	raw, err := fslink.ReadFile(filepath.Join(packDir, packManifestName))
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
	fileSet := make(map[string]struct{}, len(manifest.Files))
	for _, f := range manifest.Files {
		if !validPackFileName(f.Name) || f.Size <= 0 || !validPackDigest(f.Digest) {
			return "", fmt.Errorf("%w: invalid manifest entry %q", errPackVerification, f.Name)
		}
		fileSet[f.Name] = struct{}{}
	}
	if _, ok := fileSet[pack.Library]; !ok {
		return "", fmt.Errorf("%w: primary library %s missing from manifest", errPackVerification, pack.Library)
	}
	for _, name := range pack.ExtractFiles {
		if _, ok := fileSet[name]; !ok {
			return "", fmt.Errorf("%w: required library %s missing from manifest", errPackVerification, name)
		}
	}
	missing, err := MissingModel(packDir, manifest.Files, verifyContent)
	if err != nil {
		return "", err
	}
	if len(missing) != 0 {
		return "", fmt.Errorf("%w: %s is missing or corrupt", errPackVerification, missing[0].Name)
	}
	return filepath.Join(packDir, pack.Library), nil
}

// ReusePack installs pack into bundle from another version's bundle beside it,
// which saves a large download when both pin the same archives. It hard-links
// the verified files, so removing either bundle leaves the other complete. It
// reports false when no copy can be reused. The caller holds the install lock.
func ReusePack(ctx context.Context, bundle string, pack GPUPack) bool {
	versions := filepath.Dir(bundle)
	entries, err := os.ReadDir(versions)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		other := filepath.Join(versions, entry.Name())
		if other == filepath.Clean(bundle) {
			continue
		}
		if _, err := VerifyPack(other, pack); err != nil {
			continue
		}
		return linkPack(ctx, other, bundle, pack) == nil
	}
	return false
}

func linkPack(ctx context.Context, from, bundle string, pack GPUPack) (err error) {
	source := GPUPackDir(from, pack.Name)
	raw, err := fslink.ReadFile(filepath.Join(source, packManifestName))
	if err != nil {
		return err
	}
	var manifest PackManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return err
	}
	// Link only the files that were verified. The server loads every library in
	// the folder.
	names := []string{packManifestName}
	for _, file := range manifest.Files {
		names = append(names, file.Name)
	}
	stage, err := os.MkdirTemp(bundle, ".pack-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(stage)) }()
	staged := filepath.Join(stage, pack.Name)
	if err := safefileio.EnsurePrivateDir(staged); err != nil {
		return err
	}
	for _, name := range names {
		if err := os.Link(filepath.Join(source, name), filepath.Join(staged, name)); err != nil {
			return err
		}
	}
	if err := publishPackDir(ctx, bundle, staged, GPUPackDir(bundle, pack.Name), pack); err != nil {
		return err
	}
	_, err = VerifyPack(bundle, pack)
	return err
}

// DownloadAndExtractPack atomically downloads every pinned archive in pack
// (verifying exact size and SHA-256 via atomicfile before rename), extracts
// needed native shared libraries into a staging directory, writes a verified
// manifest.json, and atomically publishes into packs/<name>/ beside bundle.
func DownloadAndExtractPack(ctx context.Context, client *http.Client, bundle, stage string, pack GPUPack, progress io.Writer) error {
	return downloadAndExtractPack(ctx, client, "", bundle, stage, pack, progress, nil)
}

// ExtractPackFromDir installs pack without network access by reading and
// verifying its pinned archives from sourceDir under their upstream file names.
func ExtractPackFromDir(ctx context.Context, sourceDir, bundle, stage string, pack GPUPack, progress io.Writer) error {
	return downloadAndExtractPack(ctx, nil, sourceDir, bundle, stage, pack, progress, nil)
}

func downloadAndExtractPack(
	ctx context.Context,
	client *http.Client,
	sourceDir, bundle, stage string,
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
	if sourceDir != "" {
		var missing []Asset
		for _, archive := range pack.Archives {
			_, ok, err := FindSourceAsset(sourceDir, archive)
			if err != nil {
				return err
			}
			if !ok {
				missing = append(missing, archive)
			}
		}
		if len(missing) > 0 {
			return &MissingSourceAssetsError{SourceDir: sourceDir, Missing: missing}
		}
	}
	downloadDir := filepath.Join(stage, "pack-dl-"+pack.Name)
	if err := safefileio.EnsurePrivateDir(downloadDir); err != nil {
		return err
	}
	extractDir := filepath.Join(stage, "pack-out-"+pack.Name)
	if err := safefileio.EnsurePrivateDir(extractDir); err != nil {
		return err
	}
	extracted := make(map[string]Asset)
	for _, archive := range pack.Archives {
		if err := ctx.Err(); err != nil {
			return err
		}
		if sourceDir != "" {
			if err := CopyVerifiedAsset(ctx, sourceDir, downloadDir, archive, progress, atomicfile.WithStagingDir(stage)); err != nil {
				return fmt.Errorf("stage pack %s: %w", pack.Name, err)
			}
		} else {
			if err := DownloadAsset(ctx, client, downloadDir, archive, progress, atomicfile.WithStagingDir(stage)); err != nil {
				return fmt.Errorf("download pack %s: %w", pack.Name, err)
			}
		}
		archivePath := filepath.Join(downloadDir, archive.Name)
		if err := extractPackArchive(ctx, archivePath, extractDir, pack, extracted, wrapExtract); err != nil {
			return fmt.Errorf("extract pack %s (%s): %w", pack.Name, archive.Name, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := extracted[pack.Library]; !ok {
		return fmt.Errorf("pack %s archives did not produce %s", pack.Name, pack.Library)
	}
	for _, name := range pack.ExtractFiles {
		if _, ok := extracted[name]; !ok {
			return fmt.Errorf("pack %s archives did not produce %s", pack.Name, name)
		}
	}
	files := make([]Asset, 0, len(extracted))
	for _, a := range extracted {
		files = append(files, a)
	}
	slices.SortFunc(files, func(a, b Asset) int { return strings.Compare(a.Name, b.Name) })
	manifest := PackManifest{
		Schema:         packManifestSchema,
		Pack:           pack.Name,
		Kind:           pack.Kind,
		Library:        pack.Library,
		ArchiveDigests: pack.ArchiveDigests(),
		Files:          files,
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
	if err := safefileio.EnsurePrivateDir(packsDir); err != nil {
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

func extractPackArchive(ctx context.Context, archivePath, destDir string, pack GPUPack, extracted map[string]Asset, wrap func(io.Reader) io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch {
	case strings.HasSuffix(archivePath, ".whl") || strings.HasSuffix(archivePath, ".zip"):
		return extractZipArchive(ctx, archivePath, destDir, pack, extracted, wrap)
	case strings.HasSuffix(archivePath, ".tar.gz") || strings.HasSuffix(archivePath, ".tgz"):
		return extractTarGzArchive(ctx, archivePath, destDir, pack, extracted, wrap)
	default:
		return fmt.Errorf("unsupported pack archive format %q", filepath.Base(archivePath))
	}
}

func wantPackFile(name string, pack GPUPack) bool {
	if !validPackFileName(name) {
		return false
	}
	if len(pack.ExtractFiles) > 0 {
		return slices.Contains(pack.ExtractFiles, name)
	}
	if pack.GOOS == "windows" {
		return strings.HasSuffix(strings.ToLower(name), ".dll")
	}
	return strings.HasSuffix(name, ".so") || strings.Contains(name, ".so.")
}

func extractZipArchive(ctx context.Context, archivePath, destDir string, pack GPUPack, extracted map[string]Asset, wrap func(io.Reader) io.Reader) error {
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
		if !wantPackFile(base, pack) {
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
	}
	return nil
}

func extractTarGzArchive(ctx context.Context, archivePath, destDir string, pack GPUPack, extracted map[string]Asset, wrap func(io.Reader) io.Reader) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	gz, err := gzip.NewReader(&contextio.Reader{Context: ctx, Reader: file})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return nil
		}
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		base := path.Base(hdr.Name)
		if !wantPackFile(base, pack) {
			continue
		}
		var src io.Reader = tr
		if wrap != nil {
			src = wrap(src)
		}
		asset, err := writeVerifiedLib(ctx, src, filepath.Join(destDir, base), base)
		if err != nil {
			return err
		}
		extracted[base] = asset
	}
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
	n, err := io.Copy(io.MultiWriter(file, hash), &contextio.Reader{Context: ctx, Reader: r})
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
