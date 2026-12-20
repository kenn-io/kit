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
	resolved, err := trustedSecretPath(path, uint32(os.Geteuid()), hiddenHomeParents())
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
	resolved, err := trustedSecretPath(dir+".", uint32(os.Geteuid()), refuseHiddenOwner)
	if err != nil {
		return "", nil, err
	}
	return filepath.Join(resolved, base), func() {}, nil
}

// hiddenOwner decides whether a secret path may pass a directory or link that
// belongs to neither root nor the user. Step is the path component that follows
// the directory, or the name of the link.
type hiddenOwner func(entry fs.FileInfo, step string) bool

func refuseHiddenOwner(fs.FileInfo, string) bool { return false }

// trustedSecretPath resolves path and checks that only root or uid controls it.
func trustedSecretPath(path string, uid uint32, accept hiddenOwner) (string, error) {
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
			err = requireSecretParent(info, child, uid, part, accept)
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
			if !ok || stat.Uid != 0 && stat.Uid != uid && !accept(child, part) {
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

func requireSecretParent(dir, child fs.FileInfo, uid uint32, step string, accept hiddenOwner) error {
	stat, ok := dir.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid == 0 || stat.Uid == uid || !accept(dir, step) {
		return requireUnsharedParentForUID(dir, child, uid)
	}
	// The sticky bit protects an entry only from users who do not own the folder.
	if dir.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w %s", ErrWritableParent, dir.Name())
	}
	return nil
}
