//go:build unix

package atomicfile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type chownCall struct {
	uid, gid int
}

func stubOwnerSeams(t *testing.T, euid int, ownerFn func(fs.FileInfo) (int, int, bool), chownFn func(*os.File, int, int) error) {
	t.Helper()
	origEUID := currentEUID
	origStat := statOwner
	origChown := chownFile
	currentEUID = func() int { return euid }
	statOwner = ownerFn
	chownFile = chownFn
	t.Cleanup(func() {
		currentEUID = origEUID
		statOwner = origStat
		chownFile = origChown
	})
}

func TestWriteFileWithPreserveOwnerExistingFile(t *testing.T) {
	require := require.New(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "settings.json")
	require.NoError(os.WriteFile(target, []byte("old"), 0o640))
	require.NoError(os.Chmod(target, 0o640))

	targetInfo, err := os.Lstat(target)
	require.NoError(err)

	var calls []chownCall
	stubOwnerSeams(t, 0,
		func(info fs.FileInfo) (int, int, bool) {
			if os.SameFile(info, targetInfo) {
				return 1000, 1001, true
			}
			return 0, 0, true
		},
		func(_ *os.File, uid, gid int) error {
			calls = append(calls, chownCall{uid: uid, gid: gid})
			return nil
		},
	)

	require.NoError(WriteFile(target, []byte("new"), WithPreserveMode(), WithPreserveOwner()))

	require.Equal([]chownCall{{uid: 1000, gid: 1001}}, calls)
	data, err := os.ReadFile(target)
	require.NoError(err)
	assert.Equal(t, "new", string(data))
	info, err := os.Stat(target)
	require.NoError(err)
	assert.Equal(t, fs.FileMode(0o640), info.Mode().Perm())
}

func TestWriteFileWithPreserveOwnerFailsClosedOnCrossUserChownError(t *testing.T) {
	require := require.New(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "settings.json")
	require.NoError(os.WriteFile(target, []byte("old"), 0o600))
	targetInfo, err := os.Lstat(target)
	require.NoError(err)

	stubOwnerSeams(t, 0,
		func(info fs.FileInfo) (int, int, bool) {
			if os.SameFile(info, targetInfo) {
				return 1000, 1000, true
			}
			return 0, 0, true
		},
		func(*os.File, int, int) error { return syscall.EPERM },
	)

	err = WriteFile(target, []byte("new"), WithPreserveOwner())
	require.ErrorIs(err, syscall.EPERM)

	data, readErr := os.ReadFile(target)
	require.NoError(readErr)
	assert.Equal(t, "old", string(data))

	entries, err := os.ReadDir(dir)
	require.NoError(err)
	assert.Len(t, entries, 1, "staging file must be cleaned up on chown failure")
}

func TestWriteFileWithPreserveOwnerGroupOnlyEPERM(t *testing.T) {
	tests := []struct {
		name    string
		mode    fs.FileMode
		wantErr bool
	}{
		{name: "no group bits ignores EPERM", mode: 0o600, wantErr: false},
		{name: "group bits fails closed on EPERM", mode: 0o640, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			dir := t.TempDir()
			target := filepath.Join(dir, "settings.json")
			require.NoError(os.WriteFile(target, []byte("old"), 0o600))
			require.NoError(os.Chmod(target, tt.mode))
			targetInfo, err := os.Lstat(target)
			require.NoError(err)

			stubOwnerSeams(t, 1000,
				func(info fs.FileInfo) (int, int, bool) {
					if os.SameFile(info, targetInfo) {
						return 1000, 2000, true
					}
					return 1000, 1000, true
				},
				func(*os.File, int, int) error { return syscall.EPERM },
			)

			err = WriteFile(target, []byte("new"), WithPreserveMode(), WithPreserveOwner())
			if tt.wantErr {
				require.ErrorIs(err, syscall.EPERM)
				data, readErr := os.ReadFile(target)
				require.NoError(readErr)
				assert.Equal(t, "old", string(data))
				return
			}
			require.NoError(err)
			data, readErr := os.ReadFile(target)
			require.NoError(readErr)
			assert.Equal(t, "new", string(data))
		})
	}
}

func TestWriteFileWithPreserveOwnerNewFileMatchesParentDir(t *testing.T) {
	t.Run("root matches parent directory owner", func(t *testing.T) {
		require := require.New(t)
		dir := t.TempDir()
		dirInfo, err := os.Stat(dir)
		require.NoError(err)
		target := filepath.Join(dir, "sidecar.json")

		var calls []chownCall
		stubOwnerSeams(t, 0,
			func(info fs.FileInfo) (int, int, bool) {
				if os.SameFile(info, dirInfo) {
					return 1000, 1001, true
				}
				return 0, 0, true
			},
			func(_ *os.File, uid, gid int) error {
				calls = append(calls, chownCall{uid: uid, gid: gid})
				return nil
			},
		)

		require.NoError(WriteFile(target, []byte("hello"), WithPreserveOwner()))
		assert.Equal(t, []chownCall{{uid: 1000, gid: 1001}}, calls)
	})

	t.Run("root fails closed on EPERM matching parent directory", func(t *testing.T) {
		require := require.New(t)
		dir := t.TempDir()
		dirInfo, err := os.Stat(dir)
		require.NoError(err)
		target := filepath.Join(dir, "sidecar.json")

		stubOwnerSeams(t, 0,
			func(info fs.FileInfo) (int, int, bool) {
				if os.SameFile(info, dirInfo) {
					return 1000, 1000, true
				}
				return 0, 0, true
			},
			func(*os.File, int, int) error { return syscall.EPERM },
		)

		err = WriteFile(target, []byte("hello"), WithPreserveOwner())
		require.ErrorIs(err, syscall.EPERM)
		entries, err := os.ReadDir(dir)
		require.NoError(err)
		assert.Empty(t, entries)
	})

	t.Run("non-root ignores EPERM matching parent directory", func(t *testing.T) {
		require := require.New(t)
		dir := t.TempDir()
		dirInfo, err := os.Stat(dir)
		require.NoError(err)
		target := filepath.Join(dir, "sidecar.json")

		stubOwnerSeams(t, 1000,
			func(info fs.FileInfo) (int, int, bool) {
				if os.SameFile(info, dirInfo) {
					return 0, 0, true
				}
				return 1000, 1000, true
			},
			func(*os.File, int, int) error { return syscall.EPERM },
		)

		require.NoError(WriteFile(target, []byte("hello"), WithPreserveOwner()))
		data, err := os.ReadFile(target)
		require.NoError(err)
		assert.Equal(t, "hello", string(data))
	})
}

func TestWithPreserveOwnerRejectedWithWithPrivate(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "secret.json")

	err := WriteFile(target, []byte("secret"), WithPrivate(), WithPreserveOwner())
	require.ErrorContains(t, err, "WithPrivate cannot be combined")

	err = WriteNew(target, []byte("secret"), WithPrivate(), WithPreserveOwner())
	require.ErrorContains(t, err, "WithPrivate cannot be combined")
}

func TestReplaceWrapsEBUSYWithMountGuidance(t *testing.T) {
	orig := renameFile
	renameFile = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EBUSY}
	}
	t.Cleanup(func() { renameFile = orig })

	err := Replace("/tmp/staging", "/tmp/mounted.json")
	require.ErrorIs(t, err, syscall.EBUSY)
	_, ok := errors.AsType[*os.LinkError](err)
	require.True(t, ok)
	assert.Contains(t, err.Error(), "single-file mount")
}
