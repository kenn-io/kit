//go:build !unix

// Package configfile provides shared filesystem helpers for agent config
// writers (agenthook and agentmcp).
package configfile

import "os"

// MkdirAllPreserveOwner delegates to os.MkdirAll on non-Unix platforms.
func MkdirAllPreserveOwner(dir string, perm os.FileMode) error {
	return os.MkdirAll(dir, perm)
}
