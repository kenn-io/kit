//go:build unix

package fslink

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenRootRejectsSwappedFIFOWithoutBlocking(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.Mkdir(dir, 0o700))

	var swapErr error
	old := beforeOpenRootReopen
	beforeOpenRootReopen = func(path string) {
		if err := os.Remove(path); err != nil {
			swapErr = err
			return
		}
		swapErr = syscall.Mkfifo(path, 0o600)
	}
	t.Cleanup(func() { beforeOpenRootReopen = old })

	root, err := OpenRoot(dir)
	require.NoError(t, swapErr)
	assert.Nil(t, root)
	assert.ErrorIs(t, err, syscall.ENOTDIR)
}
