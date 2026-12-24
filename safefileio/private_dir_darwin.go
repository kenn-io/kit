package safefileio

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// openDirFlags opens a directory without needing permission to list it.
const openDirFlags = unix.O_SEARCH

// validateDirAccess refuses a macOS access list that lets anyone in. The
// mode does not limit such a list.
func validateDirAccess(path string) error {
	dir, err := os.OpenFile(path, openDirFlags|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}
	defer func() { _ = dir.Close() }()
	return validateOpenDirAccess(dir)
}

func validateOpenDirAccess(dir *os.File) error {
	if err := validateDarwinACL(dir, true); err != nil {
		return fmt.Errorf("%s: %w", dir.Name(), err)
	}
	return nil
}
