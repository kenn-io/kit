//go:build unix

// Package configfile provides shared filesystem helpers for agent config
// writers (agenthook and agentmcp): owner-preserving directory creation under
// root and opt-in in-place fallback for single-file mounts that fail atomic
// replacement with EBUSY.
package configfile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Package-level seams so unit tests can exercise root ownership behavior
// without requiring real root privileges.
var (
	currentEUID  = os.Geteuid
	chownDirFile = func(f *os.File, uid, gid int) error { return f.Chown(uid, gid) }
	statOwner    = func(info fs.FileInfo) (uid, gid int, ok bool) {
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return 0, 0, false
		}
		return int(st.Uid), int(st.Gid), true
	}
)

type createdDirFrame struct {
	parent *os.File
	name   string
	info   fs.FileInfo
}

// MkdirAllPreserveOwner behaves like os.MkdirAll, except that when running as
// root (euid == 0) it assigns each newly created directory the uid and gid of
// the deepest pre-existing ancestor directory. Directories are created and
// chowned through pinned directory handles opened with O_NOFOLLOW|O_DIRECTORY
// so a symlink swapped into a user-owned parent cannot redirect privileged
// ownership changes or rollback removals outside the config tree.
func MkdirAllPreserveOwner(dir string, perm os.FileMode) error {
	if currentEUID() != 0 {
		return os.MkdirAll(dir, perm)
	}
	ancestorPath, missingNames, existingDir, err := splitMissingDirs(dir)
	if err != nil {
		return os.MkdirAll(dir, perm)
	}
	if existingDir {
		return nil
	}

	openHandles := make([]*os.File, 0, len(missingNames)+1)
	defer func() {
		for _, f := range slices.Backward(openHandles) {
			_ = f.Close()
		}
	}()

	ancestorFD, err := unix.Open(ancestorPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return os.MkdirAll(dir, perm)
	}
	curParent := os.NewFile(uintptr(ancestorFD), ancestorPath)
	openHandles = append(openHandles, curParent)

	ancestorInfo, err := curParent.Stat()
	if err != nil || !ancestorInfo.IsDir() {
		return os.MkdirAll(dir, perm)
	}
	wantUID, wantGID, ok := statOwner(ancestorInfo)
	if !ok || (wantUID == 0 && wantGID == 0) {
		return os.MkdirAll(dir, perm)
	}

	created := make([]createdDirFrame, 0, len(missingNames))
	rollback := func() {
		for _, frame := range slices.Backward(created) {
			removeDirIfSame(frame.parent, frame.name, frame.info)
		}
	}

	for _, name := range missingNames {
		childPath := filepath.Join(curParent.Name(), name)
		mkdirErr := unix.Mkdirat(int(curParent.Fd()), name, uint32(perm.Perm()))
		createdHere := mkdirErr == nil
		if mkdirErr != nil && !errors.Is(mkdirErr, syscall.EEXIST) {
			rollback()
			return &fs.PathError{Op: "mkdir", Path: childPath, Err: mkdirErr}
		}

		childFD, openErr := unix.Openat(
			int(curParent.Fd()),
			name,
			unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC,
			0,
		)
		if openErr != nil {
			rollback()
			return &fs.PathError{Op: "open", Path: childPath, Err: openErr}
		}
		childFile := os.NewFile(uintptr(childFD), childPath)
		openHandles = append(openHandles, childFile)

		if createdHere {
			childInfo, statErr := childFile.Stat()
			if statErr != nil {
				rollback()
				return fmt.Errorf("stat created directory %s: %w", childPath, statErr)
			}
			created = append(created, createdDirFrame{parent: curParent, name: name, info: childInfo})
			if err := chownDirFile(childFile, wantUID, wantGID); err != nil {
				rollback()
				return fmt.Errorf("match directory owner %d:%d for %s: %w", wantUID, wantGID, childPath, err)
			}
		}
		curParent = childFile
	}
	return nil
}

// splitMissingDirs walks upward from dir without lexically collapsing
// "symlink/.." in the existing prefix, returning the deepest existing ancestor
// path and the missing trailing path components from shallowest to deepest.
func splitMissingDirs(dir string) (ancestor string, missing []string, exists bool, err error) {
	cur := trimTrailingSlashes(dir)
	if cur == "" {
		return "", nil, false, errors.New("empty path")
	}
	for {
		info, statErr := os.Stat(cur)
		if statErr == nil {
			if !info.IsDir() {
				return "", nil, false, syscall.ENOTDIR
			}
			if len(missing) == 0 {
				return cur, nil, true, nil
			}
			slices.Reverse(missing)
			return cur, missing, false, nil
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return "", nil, false, statErr
		}
		parent, base, ok := splitLastComponent(cur)
		if !ok || base == "." || base == ".." {
			return "", nil, false, errors.New("cannot split missing component")
		}
		missing = append(missing, base)
		cur = parent
	}
}

func trimTrailingSlashes(p string) string {
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" && strings.HasPrefix(p, "/") {
		return "/"
	}
	return trimmed
}

func splitLastComponent(p string) (parent, base string, ok bool) {
	if p == "" || p == "/" || p == "." {
		return "", "", false
	}
	before, after, found := strings.CutLast(p, "/")
	if !found {
		return ".", p, true
	}
	if after == "" {
		return "", "", false
	}
	parent = trimTrailingSlashes(before)
	if parent == "" {
		parent = "/"
	}
	return parent, after, true
}

func removeDirIfSame(parent *os.File, name string, want fs.FileInfo) {
	wantStat, ok := want.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	var current unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), name, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return
	}
	if current.Dev != wantStat.Dev || current.Ino != wantStat.Ino {
		return
	}
	_ = unix.Unlinkat(int(parent.Fd()), name, unix.AT_REMOVEDIR)
}
