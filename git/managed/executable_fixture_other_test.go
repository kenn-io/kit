//go:build !unix

package managedworktree

import "os"

func writeExecutableFixtureFile(path string, data []byte) error {
	return os.WriteFile(path, data, 0o755)
}
