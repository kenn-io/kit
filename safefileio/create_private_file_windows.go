//go:build windows

package safefileio

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"

	"go.kenn.io/kit/internal/winpath"
)

// fileDispositionInfo mirrors FILE_DISPOSITION_INFO.
type fileDispositionInfo struct {
	DeleteFile bool
}

// CreatePrivateFile creates a regular file owned by the token user and opens it
// read-write. Its protected DACL grants access only to the current user,
// LocalSystem, and built-in Administrators from the moment it exists. It fails with an
// error wrapping fs.ErrExist when anything, including a symlink or junction,
// already exists at path. It never repairs an existing file.
func CreatePrivateFile(path string) (*os.File, error) {
	return createPrivateFile(
		path,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_FLAG_OPEN_REPARSE_POINT,
	)
}

func createPrivateFile(path string, share, flags uint32) (*os.File, error) {
	if path == "" {
		return nil, errors.New("path is empty")
	}
	path16, err := winpath.UTF16Ptr(path)
	if err != nil {
		return nil, err
	}
	userSID, err := currentWindowsUserSID()
	if err != nil {
		return nil, err
	}
	ownerSID, err := currentWindowsOwnerSID()
	if err != nil {
		return nil, err
	}
	attrs, err := privateSecurityAttributes(userSID, windows.NO_INHERITANCE)
	if err != nil {
		return nil, fmt.Errorf("build private security descriptor for %s: %w", path, err)
	}
	handle, err := windows.CreateFile(
		path16,
		windows.GENERIC_READ|windows.GENERIC_WRITE|windows.READ_CONTROL|windows.WRITE_DAC|windows.DELETE,
		share,
		attrs,
		windows.CREATE_NEW,
		flags,
		0,
	)
	if err != nil {
		// ERROR_FILE_EXISTS and ERROR_ALREADY_EXISTS match fs.ErrExist. A
		// directory at path, including a directory junction or symlink,
		// fails with ERROR_ACCESS_DENIED instead; report that as existing.
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			if _, statErr := os.Lstat(path); statErr == nil {
				err = errors.Join(fs.ErrExist, err)
			}
		}
		return nil, &fs.PathError{Op: "create", Path: path, Err: err}
	}
	if err := verifyCreatedWindowsFile(path, handle, userSID, ownerSID); err != nil {
		return nil, errors.Join(err, discardCreatedWindowsFile(path, handle))
	}
	return os.NewFile(uintptr(handle), path), nil
}

func privateFileSecurityAttributes(userSID *windows.SID) (*windows.SecurityAttributes, error) {
	return privateSecurityAttributes(userSID, windows.NO_INHERITANCE)
}

func privateSecurityAttributes(userSID *windows.SID, inheritance uint32) (*windows.SecurityAttributes, error) {
	acl, err := privateWindowsACL(userSID, inheritance)
	if err != nil {
		return nil, err
	}
	var pinner runtime.Pinner
	defer pinner.Unpin()
	// Win32 stores both pointers without a Go write barrier until ToSelfRelative.
	pinner.Pin(acl)
	pinner.Pin(userSID)
	descriptor, err := windows.NewSecurityDescriptor()
	if err != nil {
		return nil, err
	}
	// The elevated token's default owner can be Administrators, which the
	// same user's non-elevated token cannot use to establish ownership.
	if err := descriptor.SetOwner(userSID, false); err != nil {
		return nil, err
	}
	if err := descriptor.SetDACL(acl, true, false); err != nil {
		return nil, err
	}
	if err := descriptor.SetControl(windows.SE_DACL_PROTECTED, windows.SE_DACL_PROTECTED); err != nil {
		return nil, err
	}
	selfRelative, err := descriptor.ToSelfRelative()
	if err != nil {
		return nil, err
	}
	return &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: selfRelative,
	}, nil
}

func verifyCreatedWindowsFile(path string, handle windows.Handle, userSID, ownerSID *windows.SID) error {
	if err := validateWindowsFileHandle(path, handle); err != nil {
		return err
	}
	return verifyWindowsFileDACL(path, handle, userSID, ownerSID)
}

// discardCreatedWindowsFile marks the created file for deletion through its
// own handle, so a replaced path entry is never deleted, then closes it.
func discardCreatedWindowsFile(path string, handle windows.Handle) error {
	deleteErr := markWindowsFileForDeletion(handle)
	if deleteErr != nil {
		deleteErr = fmt.Errorf("delete created file %s: %w", path, deleteErr)
	}
	return errors.Join(deleteErr, windows.CloseHandle(handle))
}

func markWindowsFileForDeletion(handle windows.Handle) error {
	info := fileDispositionInfo{DeleteFile: true}
	return windows.SetFileInformationByHandle(
		handle,
		windows.FileDispositionInfo,
		(*byte)(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	)
}
