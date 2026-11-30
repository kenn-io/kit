//go:build unix

package daemon

import (
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRuntimeStoreListValidatedEmptyDirWithoutRepair(t *testing.T) {
	store := RuntimeStore{Dir: t.TempDir(), ValidateFiles: true}
	require.NoError(t, os.Chmod(store.Dir, 0o700))
	require.NoError(t, validatePrivateRuntimeDir(store.Dir))
	original := ensurePrivateRuntimeDir
	ensurePrivateRuntimeDir = func(string) error { return errors.New("unexpected directory repair") }
	t.Cleanup(func() { ensurePrivateRuntimeDir = original })

	records, err := store.List()

	require.NoError(t, err)
	require.Empty(t, records)
}
