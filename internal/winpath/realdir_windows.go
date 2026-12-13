//go:build windows

package winpath

import (
	"errors"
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
	if n >= uint32(len(buf)) {
		return "", errors.New("final path exceeds Windows limit")
	}
	final := windows.UTF16ToString(buf[:n])
	if rest, ok := strings.CutPrefix(final, `\\?\UNC\`); ok {
		return `\\` + rest, nil
	}
	return strings.TrimPrefix(final, `\\?\`), nil
}
