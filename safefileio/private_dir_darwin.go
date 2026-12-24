package safefileio

import (
	"fmt"
	"os"
	"syscall"
)

// validateDirAccess refuses a macOS access list that lets anyone in. Mode 0700
// does not limit such a list.
func validateDirAccess(path string) error {
	dir, err := os.OpenFile(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open private dir: %w", err)
	}
	defer func() { _ = dir.Close() }()
	if err := validateDarwinACL(dir, true); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
