package safefileio

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"

	"go.kenn.io/kit/fsname"
)

// isRemoteFile is replaced by tests to simulate network or FUSE parents.
var isRemoteFile = fsname.RemoteFile

// verifyParentAccessPolicy rejects a parent directory on a file system whose
// access policy mode bits cannot show. Linux POSIX ACLs need no separate
// check: a named-user or named-group entry that grants write sets the ACL
// mask, which the group bits report, so requireUnsharedParent refuses it.
func verifyParentAccessPolicy(dir *os.File) error {
	remote, err := isRemoteFile(dir)
	if err != nil {
		return err
	}
	if remote {
		return errors.New("parent is on a network or user-space file system")
	}
	return nil
}

// openPrivateParentDir opens dirPath without requiring directory read
// permission (supporting 0300 write+search directories) so CreatePrivateFile
// can check the parent filesystem and call openat on the same pinned handle.
func openPrivateParentDir(dirPath string) (*os.File, error) {
	fd, err := unix.Open(dirPath, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), dirPath), nil
}

// checkPrivateParentFilesystem refuses filesystems where ValidatePrivateCurrentUserFile
// would always fail, before CreatePrivateFile creates any file in dir.
func checkPrivateParentFilesystem(dir *os.File) error {
	remote, err := isRemoteFile(dir)
	if err != nil {
		return fmt.Errorf("inspect parent filesystem: %w", err)
	}
	var status unix.Statfs_t
	if err := unix.Fstatfs(int(dir.Fd()), &status); err != nil {
		return fmt.Errorf("inspect parent filesystem: %w", err)
	}
	if linuxFilesystemHasExternalAccessPolicy(remote, int64(status.Type)) { //nolint:unconvert // Statfs_t.Type is int32 on 32-bit Linux targets.
		return errors.New(
			"safefileio: private current-user file validation is unsupported " +
				"on filesystems with external access policy",
		)
	}
	return nil
}
