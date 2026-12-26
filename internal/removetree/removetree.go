// Package removetree prepares folders for deletion. On Unix, the entries of a
// read-only folder, such as those of a Go module cache, cannot be deleted.
package removetree

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// MakeWritable lets the owner write to every folder under root that the owner
// can read and search. It returns an error for any other folder, because nobody
// could check its files before the deletion. It does not follow links.
func MakeWritable(root string) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // Another process deleted it.
		}
		if err != nil || !entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		switch info.Mode().Perm() & 0o700 {
		case 0o700:
			return nil
		case 0o500:
		default:
			return &fs.PathError{Op: "search", Path: path, Err: fs.ErrPermission}
		}
		return os.Chmod(path, info.Mode()|0o200)
	})
}
