package embedassets

import (
	"fmt"
	"runtime"
)

// BundleTag selects a published server with the pinned model and runtime.
// Publish all six bundles and update bundleAssets and LibraryName before
// changing this tag.
const BundleTag = "v0.48.2-face.7"

type bundlePlatform struct {
	goos, goarch string
}

var bundleAssets = map[bundlePlatform]Asset{
	{"darwin", "amd64"}:  {Name: "kennembed_0.48.2-face.7_darwin_amd64.tar.gz", Digest: "66092c0ca46e1cdb004618b278eea37ee2de7e36aa535b1b085f3c550afdf990", Size: 18243529},
	{"darwin", "arm64"}:  {Name: "kennembed_0.48.2-face.7_darwin_arm64.tar.gz", Digest: "61b3db95c7aab2426ef0823b9b2cdbe191dea9bec660805a8d5c34b4094b2d93", Size: 16121374},
	{"linux", "amd64"}:   {Name: "kennembed_0.48.2-face.7_linux_amd64.tar.gz", Digest: "d131cc68b8e7396fb17e243390005de6e47135e4f048ba23f7295dec718b1eaa", Size: 14726538},
	{"linux", "arm64"}:   {Name: "kennembed_0.48.2-face.7_linux_arm64.tar.gz", Digest: "947b43e0fcb8933d65a8d77dd84db5bb24953c9a6c7d6ec3e1c0a0c144c6d2ad", Size: 13109045},
	{"windows", "amd64"}: {Name: "kennembed_0.48.2-face.7_windows_amd64.zip", Digest: "eb9d97ebd193bba9e4d57eb1f94e49152106ee36d65a9d8985f484ff20c71318", Size: 12450672},
	{"windows", "arm64"}: {Name: "kennembed_0.48.2-face.7_windows_arm64.zip", Digest: "138e0e68f81a76650871eff72a81dc3971a1c2b2a3d6ec02ef9ebf0a670a6fa3", Size: 12061112},
}

// BundleAsset returns the pinned release archive for goos and goarch.
func BundleAsset(goos, goarch string) (Asset, error) {
	asset, ok := bundleAssets[bundlePlatform{goos, goarch}]
	if !ok {
		return Asset{}, fmt.Errorf("no kennembed bundle is available for %s/%s", goos, goarch)
	}
	asset.URL = "https://github.com/kenn-io/kit/releases/download/" + BundleTag + "/" + asset.Name
	return asset, nil
}

// CurrentBundleAsset returns the pinned release archive for the running platform.
func CurrentBundleAsset() (Asset, error) {
	return BundleAsset(runtime.GOOS, runtime.GOARCH)
}

// ExecutableName is the bundle's platform executable.
func ExecutableName() string {
	if runtime.GOOS == "windows" {
		return "kennembed.exe"
	}
	return "kennembed"
}

// LibraryName is the runtime in the pinned bundle, which installs require.
func LibraryName() string {
	switch runtime.GOOS {
	case "windows":
		return "onnxruntime.dll"
	case "darwin":
		return "libonnxruntime.1.23.2.dylib"
	default:
		return "libonnxruntime.so.1.23.2"
	}
}

// BuildLibraryName is the runtime that bundles built from this source carry
// and that the server loads beside its executable. It differs from
// LibraryName until BundleTag pins a bundle built from this source.
func BuildLibraryName() string {
	// Apple silicon needs a newer runtime for CoreML. Microsoft publishes no
	// newer Intel macOS runtime.
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		return "libonnxruntime.1.32.0.dylib"
	}
	return LibraryName()
}

// NativeFiles lists required libraries, including Windows runtime dependencies.
func NativeFiles() []string {
	names := []string{LibraryName()}
	if runtime.GOOS == "windows" {
		names = append(names, "msvcp140.dll", "msvcp140_1.dll", "vcruntime140.dll", "vcruntime140_1.dll")
	}
	return names
}
