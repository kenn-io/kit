//go:build unix

package secretref_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/secretref"
)

func TestWritePrivateModes(t *testing.T) {
	for _, mask := range []int{0o002, 0o022} {
		old := syscall.Umask(mask)
		func() {
			defer syscall.Umask(old)
			dir := privateTempDir(t)
			for _, ensure := range []bool{false, true} {
				path := filepath.Join(dir, map[bool]string{false: "write", true: "ensure"}[ensure])
				if ensure {
					_, err := secretref.EnsureFile(path, func() (string, error) { return "token", nil })
					require.NoError(t, err)
				} else {
					require.NoError(t, os.WriteFile(path, []byte("old"), 0o600))
					require.NoError(t, os.Chmod(path, 0o644))
					require.NoError(t, secretref.WriteFile(path, "token"))
				}
				info, err := os.Stat(path)
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			}
		}()
	}
}

func TestEnsureFileDoesNotFollowRedirectDuringGeneration(t *testing.T) {
	base := privateTempDir(t)
	trusted := filepath.Join(base, "trusted")
	other := filepath.Join(base, "other")
	require.NoError(t, os.Mkdir(trusted, 0o700))
	require.NoError(t, os.Mkdir(other, 0o700))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(trusted, link))
	_, err := secretref.EnsureFile(filepath.Join(link, "token"), func() (string, error) {
		require.NoError(t, os.Remove(link))
		require.NoError(t, os.Symlink(other, link))
		return "token", nil
	})
	require.Error(t, err)
	assert.NoFileExists(t, filepath.Join(other, "token"))
	assert.NoFileExists(t, filepath.Join(trusted, "token"))
}

func TestEnsureFileRetargetDuringGenerationDoesNotReturnDifferentSecrets(t *testing.T) {
	base := privateTempDir(t)
	first := filepath.Join(base, "first")
	second := filepath.Join(base, "second")
	require.NoError(t, os.Mkdir(first, 0o700))
	require.NoError(t, os.Mkdir(second, 0o700))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(first, link))
	path := filepath.Join(link, "token")

	var other secretref.Secret
	got, err := secretref.EnsureFile(path, func() (string, error) {
		var otherErr error
		other, otherErr = secretref.EnsureFile(path, func() (string, error) { return "first-token", nil })
		require.NoError(t, otherErr)
		require.NoError(t, os.Remove(link))
		require.NoError(t, os.Symlink(second, link))
		return "second-token", nil
	})
	require.Error(t, err)
	assert.Empty(t, got.Value)
	assert.Equal(t, "first-token", other.Value)
	assert.NoFileExists(t, filepath.Join(second, "token"))
}

func TestReadDuringReplacement(t *testing.T) {
	path := filepath.Join(privateTempDir(t), "token")
	require.NoError(t, secretref.WriteFile(path, "first"))
	done := make(chan error, 1)
	go func() {
		for range 100 {
			if err := secretref.WriteFile(path, "second"); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for range 100 {
		_, err := (secretref.Ref{File: path}).Resolve()
		require.NoError(t, err)
		_, err = secretref.EnsureFile(path, func() (string, error) { return "unexpected", nil })
		require.NoError(t, err)
	}
	require.NoError(t, <-done)
}

func TestWriteRejectsUnsafeLocations(t *testing.T) {
	for _, linked := range []bool{false, true} {
		t.Run(map[bool]string{false: "writable parent", true: "link through writable parent"}[linked], func(t *testing.T) {
			base := privateTempDir(t)
			target := filepath.Join(base, "target")
			require.NoError(t, os.Mkdir(target, 0o700))
			path := filepath.Join(target, "key")
			writePrivateFile(t, path, "old")
			if linked {
				unsafeDir := filepath.Join(base, "unsafe")
				require.NoError(t, os.Mkdir(unsafeDir, 0o700))
				require.NoError(t, os.Symlink(target, filepath.Join(unsafeDir, "link")))
				require.NoError(t, os.Chmod(unsafeDir, 0o777))
				path = filepath.Join(unsafeDir, "link", "key")
			} else {
				require.NoError(t, os.Chmod(target, 0o775))
			}
			require.Error(t, secretref.WriteFile(path, "new"))
			missing := filepath.Join(filepath.Dir(path), "missing")
			_, err := secretref.EnsureFile(missing, func() (string, error) { return "new", nil })
			require.Error(t, err)
			data, err := os.ReadFile(filepath.Join(target, "key"))
			require.NoError(t, err)
			assert.Equal(t, "old", string(data))
			entries, err := os.ReadDir(target)
			require.NoError(t, err)
			assert.Len(t, entries, 1)
		})
	}
}

func TestWriteAndEnsureFinalLink(t *testing.T) {
	dir := privateTempDir(t)
	target := filepath.Join(dir, "target")
	writePrivateFile(t, target, "old")
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(target, link))
	require.Error(t, secretref.WriteFile(link, "new"))
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "old", string(data))
	info, err := os.Lstat(link)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSymlink)
	called := false
	got, err := secretref.EnsureFile(link, func() (string, error) { called = true; return "new", nil })
	require.NoError(t, err)
	assert.Equal(t, "old", got.Value)
	assert.False(t, called)
	dangling := filepath.Join(dir, "dangling")
	require.NoError(t, os.Symlink(filepath.Join(dir, "missing"), dangling))
	_, err = secretref.EnsureFile(dangling, func() (string, error) { called = true; return "new", nil })
	require.Error(t, err)
	assert.False(t, called)
}

func TestEnsureFileRejectsParentDirReplacement(t *testing.T) {
	root := privateTempDir(t)
	parent := filepath.Join(root, "parent")
	moved := filepath.Join(root, "parent-old")
	require.NoError(t, os.Mkdir(parent, 0o700))
	path := filepath.Join(parent, "token")
	_, err := secretref.EnsureFile(path, func() (string, error) {
		require.NoError(t, os.Rename(parent, moved))
		require.NoError(t, os.Mkdir(parent, 0o700))
		return "secret-value", nil
	})
	require.Error(t, err)
	_, statErr := os.Stat(path)
	require.ErrorIs(t, statErr, os.ErrNotExist)
}
