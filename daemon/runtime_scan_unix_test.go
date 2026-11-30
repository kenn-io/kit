//go:build unix

package daemon

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRuntimeStoreListValidatedEmptyDirWithoutRepair(t *testing.T) {
	store := RuntimeStore{Dir: t.TempDir(), ValidateFiles: true}
	original := ensurePrivateRuntimeDir
	ensurePrivateRuntimeDir = func(string) error { return errors.New("unexpected directory repair") }
	t.Cleanup(func() { ensurePrivateRuntimeDir = original })

	records, err := store.List()

	require.NoError(t, err)
	require.Empty(t, records)
}
