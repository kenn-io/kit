//go:build unix

package safefileio

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
)

// EnsurePrivateDir creates path when needed and verifies it is a non-symlink
// directory owned by the current user with mode 0700.
func EnsurePrivateDir(path string) error {
	if path == "" {
		return errors.New("path is empty")
	}
	path = withoutTrailingSlash(path)
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink", path)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("stat %s: missing owner information", path)
	}
	if stat.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("%s is not owned by current user", path)
	}
	if info.Mode().Perm() != 0o700 {
		dir, err := os.OpenFile(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return fmt.Errorf("open private dir: %w", err)
		}
		defer func() { _ = dir.Close() }()
		if err := dir.Chmod(0o700); err != nil {
			return fmt.Errorf("chmod private dir: %w", err)
		}
		info, err = dir.Stat()
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory", path)
		}
		if info.Mode().Perm() != 0o700 {
			return fmt.Errorf("%s is not mode 0700", path)
		}
		info, err = os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink", path)
		}
	}
	return validateDirAccess(path)
}

// withoutTrailingSlash names the folder itself, because Lstat follows a link
// before "/" or "/.". The rest of path stays: a link before ".." matters.
func withoutTrailingSlash(path string) string {
	for len(path) > 1 && (strings.HasSuffix(path, "/") || strings.HasSuffix(path, "/.")) {
		path = strings.TrimSuffix(strings.TrimSuffix(path, "."), "/")
	}
	return cmp.Or(path, "/")
}

// EnsurePrivateDirShallow creates and secures path like EnsurePrivateDir.
func EnsurePrivateDirShallow(path string) error {
	return EnsurePrivateDir(path)
}

// ValidatePrivateDir verifies path is a non-symlink directory owned by the
// current user with mode 0700. It never creates or chmods the directory.
func ValidatePrivateDir(path string) error {
	if path == "" {
		return errors.New("path is empty")
	}
	path = withoutTrailingSlash(path)
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("stat %s: missing owner information", path)
	}
	if stat.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("%s is not owned by current user", path)
	}
	if info.Mode().Perm() != 0o700 {
		return fmt.Errorf("%s is not mode 0700", path)
	}
	return validateDirAccess(path)
}

// OpenTrustedDir opens the directory at path after verifying that only the
// current user and root can place files in it. Unlike a private directory it
// may be a link, belong to root, or let others read it. On macOS and Windows,
// an access list that lets others in is refused even when they can only read.
// It never changes the directory.
//
// Another user who controls a link or a parent folder in path can redirect path
// at any time. Reach the files through the returned handle, which stays on the
// verified directory. On Linux and macOS the handle may not allow listing it.
func OpenTrustedDir(path string) (*os.File, error) {
	if path == "" {
		return nil, errors.New("path is empty")
	}
	dir, err := os.OpenFile(path, openDirFlags|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	if err := validateTrustedDir(path, dir); err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

func validateTrustedDir(path string, dir *os.File) error {
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("stat %s: missing owner information", path)
	}
	if stat.Uid != 0 && stat.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("%s belongs to another user", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by other users", path)
	}
	return validateOpenDirAccess(dir)
}

// ValidatePrivateDirForWrite is unsupported outside Windows.
func ValidatePrivateDirForWrite(string) error {
	return errors.ErrUnsupported
}
