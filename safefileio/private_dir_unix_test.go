//go:build unix

package safefileio_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/safefileio"
)

func TestEnsurePrivateDirRepairsPublicDir(t *testing.T) {
	tests := []struct {
		name   string
		ensure func(string) error
	}{
		{name: "ensure", ensure: safefileio.EnsurePrivateDir},
		{name: "shallow", ensure: safefileio.EnsurePrivateDirShallow},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			dir := filepath.Join("/tmp", fmt.Sprintf("kit-safefileio-public-%s-%d", tt.name, os.Getpid()))
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			require.NoError(os.RemoveAll(dir))
			require.NoError(os.MkdirAll(dir, 0o700))
			require.NoError(os.Chmod(dir, 0o777))

			require.NoError(tt.ensure(dir))

			info, err := os.Stat(dir)
			require.NoError(err)
			require.Equal(os.FileMode(0o700), info.Mode().Perm())
		})
	}
}

func TestValidatePrivateDirRejectsWithoutRepairingPublicDir(t *testing.T) {
	require := require.New(t)

	dir := filepath.Join("/tmp", fmt.Sprintf("kit-safefileio-validate-public-%d", os.Getpid()))
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	require.NoError(os.RemoveAll(dir))
	require.NoError(os.MkdirAll(dir, 0o700))
	require.NoError(os.Chmod(dir, 0o777))

	require.Error(safefileio.ValidatePrivateDir(dir))

	info, err := os.Stat(dir)
	require.NoError(err)
	require.Equal(os.FileMode(0o777), info.Mode().Perm())
}

func TestValidatePrivateDirAcceptsPrivateDir(t *testing.T) {
	dir := filepath.Join("/tmp", fmt.Sprintf("kit-safefileio-validate-private-%d", os.Getpid()))
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	require.NoError(t, os.RemoveAll(dir))
	require.NoError(t, os.MkdirAll(dir, 0o700))

	require.NoError(t, safefileio.ValidatePrivateDir(dir))
}

func TestValidatePrivateDirForWriteUnsupported(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	require.NoError(t, safefileio.ValidatePrivateDir(dir))

	require.ErrorIs(t, safefileio.ValidatePrivateDirForWrite(dir), errors.ErrUnsupported)
}

func TestEnsurePrivateDirRejectsEmptyPath(t *testing.T) {
	require.Error(t, safefileio.EnsurePrivateDir(""))
}

func TestEnsurePrivateDirRejectsSymlink(t *testing.T) {
	require := require.New(t)

	base := filepath.Join("/tmp", fmt.Sprintf("kit-safefileio-symlink-%d", os.Getpid()))
	target := base + "-target"
	t.Cleanup(func() {
		_ = os.Remove(base)
		_ = os.RemoveAll(target)
	})
	require.NoError(os.RemoveAll(base))
	require.NoError(os.RemoveAll(target))
	require.NoError(os.MkdirAll(target, 0o700))
	require.NoError(os.Symlink(target, base))

	require.Error(safefileio.EnsurePrivateDir(base))
}

func TestOpenCurrentUserFileRejectsEmptyPath(t *testing.T) {
	file, err := safefileio.OpenCurrentUserFile("")
	require.Error(t, err)
	require.Nil(t, file)
}

func TestOpenCurrentUserFileRejectsNonRegularFile(t *testing.T) {
	require := require.New(t)

	dir := filepath.Join("/tmp", fmt.Sprintf("kit-safefileio-fifo-%d", os.Getpid()))
	path := filepath.Join(dir, "record.json")
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	require.NoError(os.RemoveAll(dir))
	require.NoError(os.MkdirAll(dir, 0o700))
	require.NoError(syscall.Mkfifo(path, 0o600))

	file, err := safefileio.OpenCurrentUserFile(path)
	require.Error(err)
	require.Nil(file)
}

func TestPrivateDirRejectsSymlinkWithTrailingSlash(t *testing.T) {
	dir := t.TempDir()
	target, link := filepath.Join(dir, "target"), filepath.Join(dir, "link")
	require.NoError(t, os.Mkdir(target, 0o700))
	require.NoError(t, os.Chmod(target, 0o755)) //nolint:gosec // The folder must not be private yet.
	require.NoError(t, os.Symlink(target, link))
	for _, suffix := range []string{"/", "//", "/.", "/./"} {
		require.ErrorContains(t, safefileio.ValidatePrivateDir(link+suffix), "symlink")
		require.ErrorContains(t, safefileio.EnsurePrivateDir(link+suffix), "symlink")
	}
	info, err := os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), info.Mode().Perm())
}

func TestPrivateDirResolvesParentAfterLink(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "release", "current"), 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "project"), 0o700))
	require.NoError(t, os.Symlink("../release/current", filepath.Join(dir, "project", "current")))
	require.NoError(t, safefileio.EnsurePrivateDir(filepath.Join(dir, "project", "current")+"/../run/"))
	require.DirExists(t, filepath.Join(dir, "release", "run"))
	require.NoDirExists(t, filepath.Join(dir, "project", "run"))
}
