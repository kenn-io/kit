//go:build windows

package winpath

import (
	"io/fs"
	"strings"

	"golang.org/x/sys/windows"
)

// RealDir returns the final path of the directory dir after the system
// resolves every symlink and junction in it, which is the directory a link
// inside dir resolves its relative destination against.
// filepath.EvalSymlinks does not traverse junctions.
func RealDir(dir string) (string, error) {
	dir16, err := UTF16Ptr(dir)
	if err != nil {
		return "", &fs.PathError{Op: "realpath", Path: dir, Err: err}
	}
	handle, err := windows.CreateFile(
		dir16,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return "", &fs.PathError{Op: "realpath", Path: dir, Err: err}
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	return FinalPath(handle)
}

// FinalPath returns the normalized DOS path of an open handle.
func FinalPath(handle windows.Handle) (string, error) {
	buf := make([]uint16, windows.MAX_LONG_PATH)
	// Flags 0 is FILE_NAME_NORMALIZED|VOLUME_NAME_DOS: a `\\?\` path.
	n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
	if err != nil {
		return "", err
	}
	return trimExtended(windows.UTF16ToString(buf[:n])), nil
}

// Short returns path with each component replaced by its 8.3 short name. A
// component keeps its long name if the volume stores no short one.
func Short(path string) (string, error) {
	path16, err := UTF16Ptr(path)
	if err != nil {
		return "", &fs.PathError{Op: "shortpath", Path: path, Err: err}
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetShortPathName(path16, &buf[0], uint32(len(buf)))
	if err != nil {
		return "", &fs.PathError{Op: "shortpath", Path: path, Err: err}
	}
	return trimExtended(windows.UTF16ToString(buf[:n])), nil
}

func trimExtended(path string) string {
	if rest, ok := strings.CutPrefix(path, `\\?\UNC\`); ok {
		return `\\` + rest
	}
	return strings.TrimPrefix(path, `\\?\`)
}
