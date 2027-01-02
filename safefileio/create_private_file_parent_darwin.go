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

// verifyParentAccessPolicy rejects a parent directory whose file system or
// macOS extended ACL can grant access that its mode bits do not show.
func verifyParentAccessPolicy(dir *os.File) error {
	if err := rejectRemoteParent(dir); err != nil {
		return err
	}
	return validateDarwinExtendedACL(dir)
}

func rejectRemoteParent(dir *os.File) error {
	remote, err := isRemoteFile(dir)
	if err != nil {
		return err
	}
	if remote {
		return errors.New("parent is on a network or user-space file system")
	}
	return nil
}

// openPrivateParentDir opens dirPath with O_SEARCH so CreatePrivateFile works
// in 0300 (write+search, non-readable) directories and pins the parent handle
// for both the filesystem check and openat creation.
func openPrivateParentDir(dirPath string) (*os.File, error) {
	fd, err := unix.Open(dirPath, unix.O_SEARCH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), dirPath), nil
}

// checkPrivateParentFilesystem refuses remote and FUSE filesystems before
// CreatePrivateFile creates any file in dir.
func checkPrivateParentFilesystem(dir *os.File) error {
	remote, err := isRemoteFile(dir)
	if err != nil {
		return fmt.Errorf("inspect parent filesystem: %w", err)
	}
	if remote {
		return errors.New(
			"safefileio: private current-user file validation is unsupported " +
				"on remote filesystems",
		)
	}
	return nil
}
