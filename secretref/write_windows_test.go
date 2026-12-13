//go:build windows

package secretref_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/fslink"
	"go.kenn.io/kit/secretref"
)

func TestEnsureFileKeepsValidatedJunctionTarget(t *testing.T) {
	base := privateTempDir(t)
	first := filepath.Join(base, "first")
	second := filepath.Join(base, "second")
	require.NoError(t, os.Mkdir(first, 0o700))
	require.NoError(t, os.Mkdir(second, 0o700))
	link := filepath.Join(base, "junction")
	require.NoError(t, fslink.CreateJunction(first, link))
	got, err := secretref.EnsureFile(filepath.Join(link, "token"), func() (string, error) {
		require.NoError(t, os.Remove(link))
		require.NoError(t, fslink.CreateJunction(second, link))
		return "token", nil
	})
	require.NoError(t, err)
	assert.Equal(t, "token", got.Value)
	assert.NoFileExists(t, filepath.Join(first, "token"))
	data, err := os.ReadFile(filepath.Join(second, "token"))
	require.NoError(t, err)
	assert.Equal(t, "token\n", string(data))
}
