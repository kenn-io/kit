//go:build windows

package daemon

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// Windows reports WSAECONNREFUSED both for a socket file with no listener and
// for a missing path; neither maps to syscall.ECONNREFUSED. HTTPClient reports a
// missing folder as os.ErrNotExist before it dials.
func isStaleUnixSocketDialError(err error) bool {
	return errors.Is(err, windows.WSAECONNREFUSED) || errors.Is(err, os.ErrNotExist)
}
