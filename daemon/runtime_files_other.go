//go:build !windows

package daemon

import (
	"github.com/gofrs/flock"

	"go.kenn.io/kit/atomicfile"
)

func runtimeRecordPermissions() atomicfile.Option {
	return atomicfile.WithPerm(0o644)
}

func newLockFile(path string) (*flock.Flock, error) {
	return flock.New(path), nil
}
