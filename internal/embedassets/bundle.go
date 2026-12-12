package embedassets

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
)

// BundleTag selects a published server with the pinned model and runtime.
// Publish all six bundles and update pinnedBundles before changing this tag.
const BundleTag = "v0.48.2-face.7"

// Bundle describes a pinned release archive and the native runtime files
// expected beside the server executable after extraction.
type Bundle struct {
	Asset       Asset
	NativeFiles []string
}

// BundlePlatform identifies a target operating system and architecture in a
// pinned bundle table.
type BundlePlatform struct {
	GOOS, GOARCH string
}

var (
	ort1232DarwinFiles = []string{"libonnxruntime.1.23.2.dylib"}
	ort1232LinuxFiles  = []string{"libonnxruntime.so.1.23.2"}
	ortWindowsCRTFiles = []string{"onnxruntime.dll", "msvcp140.dll", "msvcp140_1.dll", "vcruntime140.dll", "vcruntime140_1.dll"}
	pinnedBundles      = map[BundlePlatform]Bundle{
		{GOOS: "darwin", GOARCH: "amd64"}:  {Asset: Asset{Name: "kennembed_0.48.2-face.7_darwin_amd64.tar.gz", Digest: "66092c0ca46e1cdb004618b278eea37ee2de7e36aa535b1b085f3c550afdf990", Size: 18243529}, NativeFiles: ort1232DarwinFiles},
		{GOOS: "darwin", GOARCH: "arm64"}:  {Asset: Asset{Name: "kennembed_0.48.2-face.7_darwin_arm64.tar.gz", Digest: "61b3db95c7aab2426ef0823b9b2cdbe191dea9bec660805a8d5c34b4094b2d93", Size: 16121374}, NativeFiles: ort1232DarwinFiles},
		{GOOS: "linux", GOARCH: "amd64"}:   {Asset: Asset{Name: "kennembed_0.48.2-face.7_linux_amd64.tar.gz", Digest: "d131cc68b8e7396fb17e243390005de6e47135e4f048ba23f7295dec718b1eaa", Size: 14726538}, NativeFiles: ort1232LinuxFiles},
		{GOOS: "linux", GOARCH: "arm64"}:   {Asset: Asset{Name: "kennembed_0.48.2-face.7_linux_arm64.tar.gz", Digest: "947b43e0fcb8933d65a8d77dd84db5bb24953c9a6c7d6ec3e1c0a0c144c6d2ad", Size: 13109045}, NativeFiles: ort1232LinuxFiles},
		{GOOS: "windows", GOARCH: "amd64"}: {Asset: Asset{Name: "kennembed_0.48.2-face.7_windows_amd64.zip", Digest: "eb9d97ebd193bba9e4d57eb1f94e49152106ee36d65a9d8985f484ff20c71318", Size: 12450672}, NativeFiles: ortWindowsCRTFiles},
		{GOOS: "windows", GOARCH: "arm64"}: {Asset: Asset{Name: "kennembed_0.48.2-face.7_windows_arm64.zip", Digest: "138e0e68f81a76650871eff72a81dc3971a1c2b2a3d6ec02ef9ebf0a670a6fa3", Size: 12061112}, NativeFiles: ortWindowsCRTFiles},
	}
)

// PinnedBundle returns the pinned release archive and expected native files for
// goos and goarch.
func PinnedBundle(goos, goarch string) (Bundle, error) {
	return PinnedBundleFrom(pinnedBundles, goos, goarch)
}

// PinnedBundleFrom looks up the pinned release archive and expected native
// files for goos and goarch in bundles.
func PinnedBundleFrom(bundles map[BundlePlatform]Bundle, goos, goarch string) (Bundle, error) {
	bundle, ok := bundles[BundlePlatform{GOOS: goos, GOARCH: goarch}]
	if !ok {
		if goos == "darwin" && goarch == "amd64" {
			return Bundle{}, errors.New("kennembed does not support Intel Macs")
		}
		return Bundle{}, fmt.Errorf("no kennembed bundle is available for %s/%s", goos, goarch)
	}
	bundle.Asset.URL = "https://github.com/kenn-io/kit/releases/download/" + BundleTag + "/" + bundle.Asset.Name
	bundle.NativeFiles = slices.Clone(bundle.NativeFiles)
	return bundle, nil
}

// CurrentBundle returns the pinned release bundle for the running platform.
func CurrentBundle() (Bundle, error) {
	return PinnedBundle(runtime.GOOS, runtime.GOARCH)
}

// BundleAsset returns the pinned release archive for goos and goarch.
func BundleAsset(goos, goarch string) (Asset, error) {
	bundle, err := PinnedBundle(goos, goarch)
	if err != nil {
		return Asset{}, err
	}
	return bundle.Asset, nil
}

// CurrentBundleAsset returns the pinned release archive for the running platform.
func CurrentBundleAsset() (Asset, error) {
	return BundleAsset(runtime.GOOS, runtime.GOARCH)
}

// CurrentBundleNativeFiles returns the native runtime files expected in the
// currently pinned bundle for the running platform.
func CurrentBundleNativeFiles() ([]string, error) {
	bundle, err := CurrentBundle()
	if err != nil {
		return nil, err
	}
	return bundle.NativeFiles, nil
}

// ExecutableName is the bundle's platform executable.
func ExecutableName() string {
	if runtime.GOOS == "windows" {
		return "kennembed.exe"
	}
	return "kennembed"
}

// LibraryName is the runtime loaded beside the server.
func LibraryName() string {
	return libraryNameFor(runtime.GOOS)
}

func libraryNameFor(goos string) string {
	switch goos {
	case "windows":
		return "onnxruntime.dll"
	case "darwin":
		return "libonnxruntime.1.32.0.dylib"
	default:
		return "libonnxruntime.so.1.32.0"
	}
}

// ORTNativeFiles lists the libraries loaded for CPU face inference.
func ORTNativeFiles() []string {
	if runtime.GOOS == "windows" {
		return slices.Clone(ortWindowsCRTFiles)
	}
	return []string{LibraryName()}
}

// NativeFiles lists the required files staged by stage-onnx.py for this
// server. Require the baseline CPU backend for each architecture. Additional
// optimized variants depend on the host's instruction set.
func NativeFiles() []string {
	names := ORTNativeFiles()
	switch runtime.GOOS {
	case "darwin":
		return append(names, "libkennembed-hf.dylib", "libllama-common.1.dylib", "libllama.1.dylib",
			"libggml.1.dylib", "libggml-base.1.dylib", "libggml-cpu.1.dylib",
			"libggml-blas.1.dylib", "libggml-metal.1.dylib", "libggml-rpc.1.dylib")
	case "windows":
		cpu := "ggml-cpu-x64.dll"
		if runtime.GOARCH == "arm64" {
			cpu = "ggml-cpu.dll"
		}
		return append(names, "onnxruntime_providers_shared.dll", "kennembed-hf.dll", "llama-common.dll",
			"llama.dll", "ggml.dll", "ggml-base.dll", cpu, "ggml-vulkan.dll", "libomp.dll")
	default:
		cpu := "libggml-cpu-x64.so"
		if runtime.GOARCH == "arm64" {
			cpu = "libggml-cpu-armv8.0_1.so"
		}
		return append(names, "libonnxruntime_providers_shared.so", "libkennembed-hf.so", "libllama-common.so.1",
			"libllama.so.1", "libggml.so.1", "libggml-base.so.1", cpu, "libggml-vulkan.so", "libgomp.so.1")
	}
}
