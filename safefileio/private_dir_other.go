//go:build !unix && !windows

package safefileio

import (
	"fmt"
	"os"
	"runtime"
)

// EnsurePrivateDir fails closed when ownership and link-safe directory
// handling are unavailable.
func EnsurePrivateDir(string) error {
	return fmt.Errorf(
		"safefileio: private directory creation is unsupported on %s",
		runtime.GOOS,
	)
}

// EnsurePrivateDirShallow fails closed like EnsurePrivateDir.
func EnsurePrivateDirShallow(path string) error {
	return EnsurePrivateDir(path)
}

// ValidatePrivateDir fails closed when ownership and link-safe directory
// validation are unavailable.
func ValidatePrivateDir(string) error {
	return fmt.Errorf(
		"safefileio: private directory validation is unsupported on %s",
		runtime.GOOS,
	)
}

// ValidatePrivateDirForWrite fails closed like ValidatePrivateDir.
func ValidatePrivateDirForWrite(path string) error {
	return ValidatePrivateDir(path)
}

// OpenTrustedDir fails closed like ValidatePrivateDir.
func OpenTrustedDir(path string) (*os.File, error) {
	return nil, ValidatePrivateDir(path)
}
