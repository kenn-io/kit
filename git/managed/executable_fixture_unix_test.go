//go:build unix

package managedworktree

import (
	"os"
	"syscall"
)

func writeExecutableFixtureFile(path string, data []byte) error {
	// Close-on-exec files remain writable in a forked child until exec.
	// Keep other tests from forking with this writer open: their inherited
	// descriptor could make execution fail with "text file busy" after close.
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	return os.WriteFile(path, data, 0o755)
}
