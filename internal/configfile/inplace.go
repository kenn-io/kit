package configfile

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/pathresolve"
)

// ErrUncertainState indicates that an in-place write failed after modifying
// the file and restoring the previous contents also failed, leaving the file's
// on-disk contents uncertain. Callers must neither roll back nor finalize
// interim ownership records on this error.
var ErrUncertainState = errors.New("in-place write failed and rollback failed; file state is uncertain")

// Package-level seams for testing write, truncate, and sync failure recovery.
var (
	writeFileBytes = func(f *os.File, data []byte) error {
		for len(data) > 0 {
			n, err := f.Write(data)
			if err != nil {
				return err
			}
			if n == 0 {
				return io.ErrShortWrite
			}
			data = data[n:]
		}
		return nil
	}
	truncateFile = func(f *os.File, size int64) error { return f.Truncate(size) }
	syncFile     = func(f *os.File) error { return f.Sync() }
)

// WriteInPlace overwrites an existing regular file in place with data,
// intended only as an opt-in fallback when atomic replacement fails with
// rename EBUSY (for example, on a single-file container bind mount).
//
// expectedTarget must be the FileInfo captured for the target regular file
// before the failed atomic write; WriteInPlace verifies os.SameFile against
// the opened handle so retargeting a parent symlink cannot redirect the write
// to another file. When followLink is false, path is opened without following
// symlinks. When followLink is true, path is re-resolved with
// pathresolve.EvalSymlinks and must still point to expectedResolved before
// expectedResolved is opened without following symlinks. If validate is
// non-nil, it is called on the opened handle before any bytes are modified.
//
// Existing bytes are read before mutation. If writing or truncating fails,
// WriteInPlace attempts to restore the original content; if rollback succeeds,
// the original write/truncate error is returned without wrapping ErrPublished
// or ErrUncertainState. If rollback also fails, the returned error wraps
// ErrUncertainState. If the new content is written and truncated successfully
// and only Sync or Close fails, the returned error wraps
// atomicfile.ErrNotDurable (and thus atomicfile.ErrPublished).
func WriteInPlace(
	path string,
	data []byte,
	followLink bool,
	expectedResolved string,
	expectedTarget fs.FileInfo,
	validate func(*os.File) error,
) error {
	if expectedTarget == nil || !expectedTarget.Mode().IsRegular() {
		return fmt.Errorf("refusing in-place write for %s: original target is not an existing regular file", path)
	}
	openPath := path
	if followLink {
		resolved, err := pathresolve.EvalSymlinks(path)
		if err != nil {
			return fmt.Errorf("re-resolve symlink %s: %w", path, err)
		}
		if resolved != expectedResolved {
			return fmt.Errorf("symlink %s retargeted from %s to %s", path, expectedResolved, resolved)
		}
		openPath = resolved
	}
	f, err := openNoFollow(openPath)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()

	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", openPath, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", openPath)
	}
	if !os.SameFile(expectedTarget, info) {
		return fmt.Errorf("refusing in-place write: %s changed identity since inspection", openPath)
	}
	if validate != nil {
		if err := validate(f); err != nil {
			return err
		}
	}
	oldData, err := io.ReadAll(f)
	if err != nil {
		return fmt.Errorf("read existing %s before in-place write: %w", openPath, err)
	}
	if err := overwriteHandle(f, data); err != nil {
		if rbErr := restoreHandle(f, oldData); rbErr != nil {
			return fmt.Errorf("%w: write failed (%w); rollback failed (%w)", ErrUncertainState, err, rbErr)
		}
		return err
	}
	if err := syncFile(f); err != nil {
		return fmt.Errorf("%w: sync %s: %w", atomicfile.ErrNotDurable, openPath, err)
	}
	closed = true
	if err := f.Close(); err != nil {
		return fmt.Errorf("%w: close %s: %w", atomicfile.ErrNotDurable, openPath, err)
	}
	return nil
}

func overwriteHandle(f *os.File, data []byte) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := writeFileBytes(f, data); err != nil {
		return err
	}
	return truncateFile(f, int64(len(data)))
}

func restoreHandle(f *os.File, oldData []byte) error {
	if err := overwriteHandle(f, oldData); err != nil {
		return err
	}
	return syncFile(f)
}
