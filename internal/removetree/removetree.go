// Package removetree deletes folders that contain read-only folders, such as a
// Go module cache. On Unix, the entries of a read-only folder cannot be deleted.
package removetree

import (
	"io/fs"
	"os"
	"path/filepath"
)

// RemoveAll deletes path like os.RemoveAll. If that fails, it makes the
// remaining folders writable and tries again.
func RemoveAll(path string) error {
	err := os.RemoveAll(path)
	if err == nil {
		return nil
	}
	if changed, _ := MakeWritable(path); changed {
		err = os.RemoveAll(path)
	}
	return err
}

// MakeWritable gives the owner full access to every folder under root, and
// reports whether it changed one. It does not follow links.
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
		if mode.Perm()&0o700 == 0o700 {
			return nil
		}
		if err := os.Chmod(path, mode|0o700); err != nil {
			return err
		}
		changed = true
		return nil
	})
	return changed, err
}
