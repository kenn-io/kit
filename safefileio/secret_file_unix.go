//go:build unix

package safefileio

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// OpenSecretFile opens a regular secret file through a trusted Unix path.
// Every directory and symlink hop must be controlled by root or the effective
// user. Current-user files require 0400/0600; root files deny group/other write.
// Platform ACL/filesystem checks apply; permissions are never repaired.
//
// A Linux user namespace can hide root, so root-owned folders show another
// owner. There, folders and links that lead to the effective user's home
// directory may have a hidden owner if the folders deny group/other write. The
// file itself may not.
func OpenSecretFile(path string) (*os.File, error) {
	resolved, err := trustedSecretPath(path, hiddenHomeParents())
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(resolved, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil {
		err = validateSecretInfo(info, uint32(os.Geteuid()))
	}
	if err == nil {
		err = validateSecretAccess(file)
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func validateSecretInfo(info fs.FileInfo, uid uint32) error {
	if info == nil {
		return errors.New("secret metadata unavailable")
	}
	if !info.Mode().IsRegular() {
		return errors.New("secret must be a regular file")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("secret owner unavailable")
	}
	mode := info.Mode().Perm()
	if stat.Uid == 0 && mode&0o022 == 0 {
		return nil
	}
	if stat.Uid == uid && (mode == 0o400 || mode == 0o600) {
		return nil
	}
	return errors.New("secret must be private (0400/0600) or root-owned without group/other write")
}

// ResolveSecretPath resolves a trusted parent for a secret file write.
// The caller must prevent untrusted users from renaming the resolved folder or its ancestors.
func ResolveSecretPath(path string) (string, func(), error) {
	dir, base := filepath.Split(path)
	// Writes accept only owners this process can see.
	resolved, err := trustedSecretPath(dir+".", func(string, uint32) bool { return false })
	if err != nil {
		return "", nil, err
	}
	return filepath.Join(resolved, base), func() {}, nil
}

// trustedSecretPath resolves path. HiddenOwner decides whether a directory or
// link may belong to an owner that is neither root nor the effective user.
func trustedSecretPath(path string, hiddenOwner func(path string, uid uint32) bool) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("secret path must be absolute")
	}
	pending := strings.Split(strings.TrimPrefix(path, "/"), "/")
	current := "/"
	links := 0
	for len(pending) > 0 {
		part := pending[0]
		pending = pending[1:]
		// Preserve dot components so the kernel enforces search permissions on
		// every directory the configured path actually traverses.
		next := current
		if !strings.HasSuffix(current, string(filepath.Separator)) {
			next += string(filepath.Separator)
		}
		next += part
		child, err := os.Lstat(next)
		if err != nil {
			return "", err
		}
		dir, err := openSecretDirectory(current)
		if err != nil {
			return "", err
		}
		info, err := dir.Stat()
		if err == nil {
			err = requireSecretParent(current, info, child, hiddenOwner)
		}
		if err == nil {
			err = validateSecretParentAccess(dir)
		}
		_ = dir.Close()
		if err != nil {
			return "", err
		}
		if child.Mode()&os.ModeSymlink != 0 {
			links++
			if links > 40 {
				return "", errors.New("too many secret symlink hops")
			}
			stat, ok := child.Sys().(*syscall.Stat_t)
			if !ok || stat.Uid != 0 && stat.Uid != uint32(os.Geteuid()) && !hiddenOwner(next, stat.Uid) {
				return "", errors.New("secret symlink has an untrusted owner")
			}
			target, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			if filepath.IsAbs(target) {
				current = "/"
				target = strings.TrimPrefix(target, "/")
			}
			pending = append(strings.Split(target, "/"), pending...)
			continue
		}
		current = next
	}
	return current, nil
}

func requireSecretParent(
	path string, dir, child fs.FileInfo, hiddenOwner func(string, uint32) bool,
) error {
	euid := uint32(os.Geteuid())
	stat, ok := dir.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid == 0 || stat.Uid == euid || !hiddenOwner(path, stat.Uid) {
		return requireUnsharedParentForUID(dir, child, euid)
	}
	// The sticky bit protects an entry only from users who do not own the folder.
	if dir.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w %s", ErrWritableParent, path)
	}
	return nil
}
