//go:build linux || darwin

package safefileio

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreatePrivateFileOnRemoteFilesystemLeavesNoLeakedFile(t *testing.T) {
	require := require.New(t)
	dir := t.TempDir()
	require.NoError(os.Chmod(dir, 0o700))

	orig := isRemoteFile
	isRemoteFile = func(*os.File) (bool, error) { return true, nil }
	t.Cleanup(func() { isRemoteFile = orig })

	file, err := CreatePrivateFile(filepath.Join(dir, "secret.json"))
	require.Nil(file)
	require.ErrorContains(err, "private current-user file validation is unsupported")

	tempFile, err := CreatePrivateTemp(dir, ".secret-*.tmp")
	require.Nil(tempFile)
	require.ErrorContains(err, "private current-user file validation is unsupported")

	entries, err := os.ReadDir(dir)
	require.NoError(err)
	assert.Empty(t, entries, "failed private file creation must not leak files on unsupported filesystems")
}

func TestCreatePrivateFileRemoteParentPreservesErrExist(t *testing.T) {
	require := require.New(t)
	dir := t.TempDir()
	require.NoError(os.Chmod(dir, 0o700))

	existing := filepath.Join(dir, "existing.json")
	require.NoError(os.WriteFile(existing, []byte("keep"), 0o600))
	dangling := filepath.Join(dir, "dangling.json")
	require.NoError(os.Symlink(filepath.Join(dir, "missing"), dangling))

	orig := isRemoteFile
	isRemoteFile = func(*os.File) (bool, error) { return true, nil }
	t.Cleanup(func() { isRemoteFile = orig })

	file, err := CreatePrivateFile(existing)
	require.Nil(file)
	require.ErrorIs(err, fs.ErrExist)

	file, err = CreatePrivateFile(dangling)
	require.Nil(file)
	require.ErrorIs(err, fs.ErrExist)
}

func TestCreatePrivateFileWorksInSearchOnlyWriteDir(t *testing.T) {
	require := require.New(t)
	dir := filepath.Join(t.TempDir(), "write-search-only")
	require.NoError(os.Mkdir(dir, 0o700))
	require.NoError(os.Chmod(dir, 0o300))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	target := filepath.Join(dir, "secret.json")
	file, err := CreatePrivateFile(target)
	require.NoError(err)
	require.NoError(file.Close())
}

func TestCreatePrivateFileChecksKernelParentForSymlinkDotDot(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	lexicalDir := filepath.Join(root, "lexical")
	realParent := filepath.Join(root, "real")
	realSub := filepath.Join(realParent, "sub")
	require.NoError(os.MkdirAll(lexicalDir, 0o700))
	require.NoError(os.MkdirAll(realSub, 0o700))
	require.NoError(os.Symlink(realSub, filepath.Join(lexicalDir, "link")))

	realParentInfo, err := os.Stat(realParent)
	require.NoError(err)

	var checkedSameAsReal bool
	orig := isRemoteFile
	isRemoteFile = func(dir *os.File) (bool, error) {
		info, statErr := dir.Stat()
		if statErr != nil {
			return false, statErr
		}
		if os.SameFile(info, realParentInfo) {
			checkedSameAsReal = true
			return true, nil
		}
		return false, nil
	}
	t.Cleanup(func() { isRemoteFile = orig })

	// Unclean path: lexical/link/../secret.json resolves to real/secret.json,
	// not lexical/secret.json.
	unclean := filepath.Join(lexicalDir, "link") + "/../secret.json"
	file, err := CreatePrivateFile(unclean)
	require.Nil(file)
	require.ErrorContains(err, "private current-user file validation is unsupported")
	assert.True(t, checkedSameAsReal, "precheck must inspect the kernel-resolved parent of symlink/..")
	assert.NoFileExists(t, filepath.Join(realParent, "secret.json"))
	assert.NoFileExists(t, filepath.Join(lexicalDir, "secret.json"))
}
