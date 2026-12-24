package safefileio

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// validateDirAccess refuses a macOS access list that lets anyone in. The
// mode does not limit such a list. O_SEARCH works without read permission.
func validateDirAccess(path string) error {
	dir, err := os.OpenFile(path, unix.O_SEARCH|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}
	defer func() { _ = dir.Close() }()
	if err := validateDarwinACL(dir, true); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
