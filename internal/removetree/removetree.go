// Package removetree prepares folders for deletion. On Unix, the entries of a
// read-only folder, such as those of a Go module cache, cannot be deleted.
package removetree

import (
	"io/fs"
	"os"
	"path/filepath"
)

// MakeWritable lets the owner write to every folder under root that the owner
// can read and search, and reports whether it changed one. Another folder may
// hold files that nobody could check before the deletion, so it stays closed.
// MakeWritable does not follow links.
func MakeWritable(root string) (changed bool, err error) {
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		if mode.Perm()&0o700 != 0o500 {
			return nil
		}
		if err := os.Chmod(path, mode|0o200); err != nil {
			return err
		}
		changed = true
		return nil
	})
	return changed, err
}
