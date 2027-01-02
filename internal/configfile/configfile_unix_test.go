//go:build unix

package configfile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/atomicfile"
)

func TestMkdirAllPreserveOwnerUnderRoot(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	rootInfo, err := os.Stat(root)
	require.NoError(err)

	type call struct {
		path     string
		uid, gid int
	}
	var calls []call

	origEUID := currentEUID
	origStat := statOwner
	origChown := chownDirFile
	currentEUID = func() int { return 0 }
	statOwner = func(info fs.FileInfo) (int, int, bool) {
		if os.SameFile(info, rootInfo) {
			return 1000, 1001, true
		}
		return 0, 0, true
	}
	chownDirFile = func(f *os.File, uid, gid int) error {
		info, statErr := f.Stat()
		require.NoError(statErr)
		require.True(info.IsDir(), "chown must run on open directory handle")
		calls = append(calls, call{path: f.Name(), uid: uid, gid: gid})
		return nil
	}
	t.Cleanup(func() {
		currentEUID = origEUID
		statOwner = origStat
		chownDirFile = origChown
	})

	nested := filepath.Join(root, ".claude", "hooks")
	require.NoError(MkdirAllPreserveOwner(nested, 0o700))

	assert.DirExists(t, nested)
	assert.Equal(t, []call{
		{path: filepath.Join(root, ".claude"), uid: 1000, gid: 1001},
		{path: nested, uid: 1000, gid: 1001},
	}, calls)
}

func TestMkdirAllPreserveOwnerCleansUpOnChownFailureAndPreservesReplacedDir(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	rootInfo, err := os.Stat(root)
	require.NoError(err)

	origEUID := currentEUID
	origStat := statOwner
	origChown := chownDirFile
	currentEUID = func() int { return 0 }
	statOwner = func(info fs.FileInfo) (int, int, bool) {
		if os.SameFile(info, rootInfo) {
			return 1000, 1001, true
		}
		return 0, 0, true
	}
	count := 0
	chownDirFile = func(*os.File, int, int) error {
		count++
		if count == 2 {
			return syscall.EPERM
		}
		return nil
	}
	t.Cleanup(func() {
		currentEUID = origEUID
		statOwner = origStat
		chownDirFile = origChown
	})

	nested := filepath.Join(root, ".claude", "hooks")
	err = MkdirAllPreserveOwner(nested, 0o700)
	require.ErrorIs(err, syscall.EPERM)
	assert.NoDirExists(t, filepath.Join(root, ".claude"))

	// If a symlink is swapped into a missing component during creation,
	// Openat with O_NOFOLLOW must fail without chowning the symlink target.
	outside := filepath.Join(t.TempDir(), "outside")
	require.NoError(os.Mkdir(outside, 0o700))

	raceRoot := t.TempDir()
	raceInfo, err := os.Stat(raceRoot)
	require.NoError(err)
	statOwner = func(info fs.FileInfo) (int, int, bool) {
		if os.SameFile(info, raceInfo) {
			return 1000, 1001, true
		}
		return 0, 0, true
	}
	chowned := false
	targetDir := filepath.Join(raceRoot, "step1", "step2")
	chownDirFile = func(*os.File, int, int) error {
		// While step1 is being created, pre-create step2 as a symlink to outside.
		if !chowned {
			chowned = true
			require.NoError(os.Symlink(outside, targetDir))
			return nil
		}
		require.FailNow("must not chown symlink target")
		return nil
	}
	err = MkdirAllPreserveOwner(targetDir, 0o700)
	require.Error(err)
	assert.DirExists(t, outside, "rollback must never touch outside symlink target")
}

func TestIsReplaceBusyErrorClassification(t *testing.T) {
	renameBusy := fmt.Errorf("atomicfile: commit x: %w", &os.LinkError{Op: "rename", Old: "a", New: "b", Err: syscall.EBUSY})
	assert.True(t, IsReplaceBusyError(renameBusy))

	// Must reject published, staging-left, non-rename LinkError, and PathError.
	assert.False(t, IsReplaceBusyError(errors.Join(renameBusy, atomicfile.ErrPublished)))
	assert.False(t, IsReplaceBusyError(errors.Join(renameBusy, atomicfile.ErrStagingLeft)))
	assert.False(t, IsReplaceBusyError(&os.LinkError{Op: "link", Old: "a", New: "b", Err: syscall.EBUSY}))
	assert.False(t, IsReplaceBusyError(&os.PathError{Op: "sync", Path: "b", Err: syscall.EBUSY}))
	assert.False(t, IsReplaceBusyError(&os.LinkError{Op: "rename", Old: "a", New: "b", Err: syscall.EPERM}))
}
