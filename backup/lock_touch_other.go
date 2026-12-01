//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris && !windows

package backup

import "os"

// Rewrite an unchanged byte through the verified handle to refresh its mtime.
func touchLockFile(f *os.File) error {
	var b [1]byte
	if _, err := f.ReadAt(b[:], 0); err != nil {
		return err
	}
	_, err := f.WriteAt(b[:], 0)
	return err
}
