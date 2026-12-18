package embedassets

import (
	"errors"
	"fmt"
	"net/url"
	"runtime"
	"slices"
)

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

var ortWindowsCRTFiles = []string{"onnxruntime.dll", "msvcp140.dll", "msvcp140_1.dll", "vcruntime140.dll", "vcruntime140_1.dll"}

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
	bundle.Asset.URL = "https://github.com/" + bundleRepository + "/releases/download/" + url.PathEscape(bundleRelease) + "/" + bundle.Asset.Name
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
	return ortNativeFilesFor(runtime.GOOS)
}

func ortNativeFilesFor(goos string) []string {
	if goos == "windows" {
		return slices.Clone(ortWindowsCRTFiles)
	}
	return []string{libraryNameFor(goos)}
}

// NativeFiles lists the required files staged by stage-onnx.py for this
// server. Require the baseline CPU backend for each architecture. Additional
// optimized variants depend on the host's instruction set.
func NativeFiles() []string {
	return NativeFilesFor(runtime.GOOS, runtime.GOARCH)
}

// NativeFilesFor lists required libraries for a release target.
func NativeFilesFor(goos, goarch string) []string {
	names := ortNativeFilesFor(goos)
	switch goos {
	case "darwin":
		return append(names, "libkennembed-hf.dylib", "libllama-common.1.dylib", "libmtmd.1.dylib", "libllama.1.dylib",
			"libggml.1.dylib", "libggml-base.1.dylib", "libggml-cpu.1.dylib",
			"libggml-blas.1.dylib", "libggml-metal.1.dylib", "libggml-rpc.1.dylib")
	case "windows":
		cpu := "ggml-cpu-x64.dll"
		if goarch == "arm64" {
			cpu = "ggml-cpu.dll"
		}
		return append(names, "onnxruntime_providers_shared.dll", "kennembed-hf.dll", "llama-common.dll", "mtmd.dll",
			"llama.dll", "ggml.dll", "ggml-base.dll", cpu, "ggml-vulkan.dll", "libomp.dll")
	default:
		cpu := "libggml-cpu-x64.so"
		if goarch == "arm64" {
			cpu = "libggml-cpu-armv8.0_1.so"
		}
		return append(names, "libonnxruntime_providers_shared.so", "libkennembed-hf.so", "libllama-common.so.1", "libmtmd.so.1",
			"libllama.so.1", "libggml.so.1", "libggml-base.so.1", cpu, "libggml-vulkan.so", "libgomp.so.1")
	}
}
