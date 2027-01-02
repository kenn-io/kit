//go:build unix

package atomicfile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Package-level seams so unit tests can exercise root/cross-user ownership
// handling without requiring real root privileges.
var (
	chownFile   = func(f *os.File, uid, gid int) error { return f.Chown(uid, gid) }
	currentEUID = os.Geteuid
	statOwner   = func(info fs.FileInfo) (uid, gid int, ok bool) {
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return 0, 0, false
		}
		return int(st.Uid), int(st.Gid), true
	}
)

// applyPreservedOwner gives staged the owner and group of the existing regular
// target, or of target's parent directory when target does not yet exist.
//
// For an existing target owned by another user, failing to match the owner
// returns an error so a privileged writer (such as root under sudo) never
// silently replaces a user's file with one the user can no longer read. For a
// new file, a non-root writer that lacks permission to match a root-owned
// directory (such as /tmp) keeps its own ownership, while root fails closed if
// it cannot match the directory's owner.
func applyPreservedOwner(staged *os.File, target string, targetInfo fs.FileInfo, perm fs.FileMode, umask bool) error {
	curInfo, err := staged.Stat()
	if err != nil {
		return fmt.Errorf("stat staging file: %w", err)
	}
	curUID, curGID, ok := statOwner(curInfo)
	if !ok {
		return nil
	}
	effectivePerm := perm
	if umask {
		effectivePerm = curInfo.Mode().Perm()
	}

	if targetInfo != nil && targetInfo.Mode().IsRegular() {
		wantUID, wantGID, ok := statOwner(targetInfo)
		if !ok || (curUID == wantUID && curGID == wantGID) {
			return nil
		}
		if err := chownFile(staged, wantUID, wantGID); err != nil {
			// Same owner, only group differed, and the file grants no group
			// permissions: keep the file rather than fail an unprivileged
			// user who is not a member of the existing file's group.
			if curUID == wantUID && errors.Is(err, syscall.EPERM) && effectivePerm&0o070 == 0 {
				return nil
			}
			return fmt.Errorf("preserve owner %d:%d on %s: %w", wantUID, wantGID, target, err)
		}
		return nil
	}

	dirInfo, err := os.Stat(filepath.Dir(target))
	if err != nil {
		return fmt.Errorf("stat target directory: %w", err)
	}
	dirUID, dirGID, ok := statOwner(dirInfo)
	if !ok || (curUID == dirUID && curGID == dirGID) {
		return nil
	}
	if err := chownFile(staged, dirUID, dirGID); err != nil {
		if currentEUID() != 0 && errors.Is(err, syscall.EPERM) {
			return nil
		}
		return fmt.Errorf("match directory owner %d:%d for %s: %w", dirUID, dirGID, target, err)
	}
	return nil
}
