package daemon

import (
	"errors"
	"os"

	"github.com/gofrs/flock"

	"go.kenn.io/kit/atomicfile"
)

func runtimeRecordPermissions() atomicfile.Option {
	return atomicfile.WithPrivate()
}

func newLockFile(path string) (*flock.Flock, error) {
	// Publish a closed, user-owned file before flock opens it. Concurrent
	// creators must never replace the file another process already locked.
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		if err := atomicfile.WriteNew(path, nil, atomicfile.WithPrivate()); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return flock.New(path, flock.SetFlag(os.O_RDONLY)), nil
}
