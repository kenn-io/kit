//go:build unix

package daemon

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// validateSocketDir refuses a folder where another user could plant a socket.
// It accepts one that root owns, such as a folder in /run that a service manager
// made. A missing folder is left to the dial error.
func validateSocketDir(path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("stat %s: missing owner information", path)
	}
	if stat.Uid != 0 && stat.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("daemon socket folder %s belongs to another user", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("daemon socket folder %s is writable by other users", path)
	}
	return nil
}
