//go:build windows

package atomicfile

import (
	"os"
	"path/filepath"

	"go.kenn.io/kit/internal/winpath"
)

// resolveLinkDest returns the path named by a link in linkDir whose
// destination is dest. A relative dest is joined to linkDir's real directory,
// since links in linkDir itself are resolved before the destination is
// applied. Joining applies ".." in dest lexically, which matches Windows:
// Win32 path normalization removes ".." before the kernel resolves any
// reparse point in the remaining path. A destination rooted without a volume
// (`\dir`) names a path on the link's volume.
func resolveLinkDest(linkDir, dest string) (string, error) {
	if filepath.IsAbs(dest) {
		return dest, nil
	}
	dir, err := winpath.RealDir(linkDir)
	if err != nil {
		return "", err
	}
	if filepath.VolumeName(dest) == "" && dest != "" && os.IsPathSeparator(dest[0]) {
		return filepath.VolumeName(dir) + dest, nil
	}
	return filepath.Join(dir, dest), nil
}

// canonicalPath returns path made absolute. Win32 normalization applies ".."
// lexically before reparse points resolve, so cleaning matches the system.
func canonicalPath(path string) (string, error) {
	return filepath.Abs(path)
}
