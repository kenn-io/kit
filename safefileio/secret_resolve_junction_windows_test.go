//go:build windows

package safefileio_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/fslink"
	"go.kenn.io/kit/safefileio"
)

func TestResolveSecretPathKeepsJunctionTarget(t *testing.T) {
	base := t.TempDir()
	first, second := filepath.Join(base, "first"), filepath.Join(base, "second")
	require.NoError(t, os.Mkdir(first, 0o700))
	require.NoError(t, os.Mkdir(second, 0o700))
	link := filepath.Join(base, "link")
	require.NoError(t, fslink.CreateJunction(first, link))
	resolved, release, err := safefileio.ResolveSecretPath(filepath.Join(link, "token"))
	require.NoError(t, err)
	defer release()
	require.NoError(t, os.Remove(link))
	require.NoError(t, fslink.CreateJunction(second, link))
	require.NoError(t, os.WriteFile(resolved, []byte("token"), 0o600))
	data, err := os.ReadFile(filepath.Join(first, "token"))
	require.NoError(t, err)
	assert.Equal(t, "token", string(data))
	assert.NoFileExists(t, filepath.Join(second, "token"))
}
