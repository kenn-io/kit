//go:build !linux

package safefileio

import (
	"fmt"
	"os"
	"runtime"
)

// OpenCredential fails because systemd credentials exist only on Linux.
func OpenCredential(_ string) (*os.File, error) {
	return nil, fmt.Errorf("safefileio: systemd credentials are unsupported on %s", runtime.GOOS)
}
