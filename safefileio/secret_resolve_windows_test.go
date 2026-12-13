//go:build windows

package safefileio

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveSecretPathGuardsDirectory(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "dir")
	require.NoError(t, os.Mkdir(dir, 0o700))
	resolved, release, err := ResolveSecretPath(filepath.Join(dir, "token"))
	require.NoError(t, err)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Error(t, os.Remove(filepath.Join(dir, entries[0].Name())))
	require.Error(t, os.Rename(dir, dir+"-moved"))
	require.Error(t, os.Rename(parent, parent+"-moved"))
	assert.Equal(t, "token", filepath.Base(resolved))
	release()
	entries, err = os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}
