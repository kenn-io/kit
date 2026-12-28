//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64)

package safefileio

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestOpenSecretFileTraversesExecutableOnlyParentProperty(t *testing.T) {
	root := privateTempDir(t)
	parent := filepath.Join(root, "search-only")
	require.NoError(t, os.Mkdir(parent, 0o700))
	path := filepath.Join(parent, "token")
	want := []byte("secret")
	require.NoError(t, os.WriteFile(path, want, 0o600))
	defer func() { _ = os.Chmod(parent, 0o700) }()

	hegel.Test(t, func(ht *hegel.T) {
		mode := fs.FileMode(hegel.Draw(ht, hegel.Integers[uint32](0, 0o777)))
		require.NoError(ht, os.Chmod(parent, mode))
		file, err := OpenSecretFile(path)
		if (os.Geteuid() != 0 && mode&0o100 == 0) || mode.Perm()&0o022 != 0 {
			require.Error(ht, err)
			assert.Nil(ht, file)
			return
		}
		require.NoError(ht, err)
		got, err := io.ReadAll(file)
		require.NoError(ht, err)
		assert.Equal(ht, want, got)
		require.NoError(ht, file.Close())
	})
}
