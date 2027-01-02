//go:build unix

package atomicfile

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// renameFile is replaced by tests to inject rename errors such as EBUSY.
var renameFile = func(oldpath, newpath string) error {
	return os.Rename(oldpath, newpath) //nolint:forbidigo // Replace is os.Rename on Unix
}

// Replace renames oldpath to newpath, atomically replacing an existing file
// at newpath. It never copies, so a rename across volumes fails. A symlink or
// junction at either path is renamed or replaced as an entry, never followed.
// A directory at newpath is never replaced: Replace fails with an error
// wrapping fs.ErrExist, as os.Rename does. That is a check just before the
// rename, not an atomic guarantee.
//
// On Unix it is os.Rename; rename(2) fails with EXDEV across devices, and
// fails with EBUSY when newpath is a single-file mount point. On Windows it
// first renames with POSIX semantics, which succeeds while another handle
// holds newpath open with FILE_SHARE_DELETE (the holder keeps reading the old
// content), and falls back to MoveFileEx where Windows or the file system does
// not support that rename. A handle opened there without FILE_SHARE_DELETE, as
// os.Open opens files, still makes Replace fail.
func Replace(oldpath, newpath string) error {
	err := renameFile(oldpath, newpath)
	if errors.Is(err, syscall.EBUSY) {
		return fmt.Errorf("%w (target may be a single-file mount; mount its parent directory instead)", err)
	}
	return err
}

func replace(oldpath, newpath string, _ bool) error {
	return Replace(oldpath, newpath)
}
