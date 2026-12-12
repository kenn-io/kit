package embedassets

const (
	// BundleTag is the version used for local cache directories and comparisons.
	BundleTag     = "v0.48.2-face.7"
	bundleRelease = BundleTag
)

var (
	ort1232DarwinFiles = []string{"libonnxruntime.1.23.2.dylib"}
	ort1232LinuxFiles  = []string{"libonnxruntime.so.1.23.2"}
	pinnedBundles      = map[BundlePlatform]Bundle{
		{GOOS: "darwin", GOARCH: "amd64"}:  {Asset: Asset{Name: "kennembed_0.48.2-face.7_darwin_amd64.tar.gz", Digest: "66092c0ca46e1cdb004618b278eea37ee2de7e36aa535b1b085f3c550afdf990", Size: 18243529}, NativeFiles: ort1232DarwinFiles},
		{GOOS: "darwin", GOARCH: "arm64"}:  {Asset: Asset{Name: "kennembed_0.48.2-face.7_darwin_arm64.tar.gz", Digest: "61b3db95c7aab2426ef0823b9b2cdbe191dea9bec660805a8d5c34b4094b2d93", Size: 16121374}, NativeFiles: ort1232DarwinFiles},
		{GOOS: "linux", GOARCH: "amd64"}:   {Asset: Asset{Name: "kennembed_0.48.2-face.7_linux_amd64.tar.gz", Digest: "d131cc68b8e7396fb17e243390005de6e47135e4f048ba23f7295dec718b1eaa", Size: 14726538}, NativeFiles: ort1232LinuxFiles},
		{GOOS: "linux", GOARCH: "arm64"}:   {Asset: Asset{Name: "kennembed_0.48.2-face.7_linux_arm64.tar.gz", Digest: "947b43e0fcb8933d65a8d77dd84db5bb24953c9a6c7d6ec3e1c0a0c144c6d2ad", Size: 13109045}, NativeFiles: ort1232LinuxFiles},
		{GOOS: "windows", GOARCH: "amd64"}: {Asset: Asset{Name: "kennembed_0.48.2-face.7_windows_amd64.zip", Digest: "eb9d97ebd193bba9e4d57eb1f94e49152106ee36d65a9d8985f484ff20c71318", Size: 12450672}, NativeFiles: ortWindowsCRTFiles},
		{GOOS: "windows", GOARCH: "arm64"}: {Asset: Asset{Name: "kennembed_0.48.2-face.7_windows_arm64.zip", Digest: "138e0e68f81a76650871eff72a81dc3971a1c2b2a3d6ec02ef9ebf0a670a6fa3", Size: 12061112}, NativeFiles: ortWindowsCRTFiles},
	}
)
