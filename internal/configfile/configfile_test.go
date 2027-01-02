package configfile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/atomicfile"
)

func mustLstat(t *testing.T, path string) fs.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	return info
}

func TestWriteInPlaceOverwritesRegularFile(t *testing.T) {
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "settings.json")
	require.NoError(os.WriteFile(path, []byte("original-longer-payload"), 0o600))
	info := mustLstat(t, path)

	// Shorter payload must truncate trailing bytes.
	require.NoError(WriteInPlace(path, []byte("short"), false, path, info, nil))
	got, err := os.ReadFile(path)
	require.NoError(err)
	assert.Equal(t, "short", string(got))

	// Longer payload must overwrite completely.
	require.NoError(WriteInPlace(path, []byte("much-longer-replacement-payload"), false, path, info, nil))
	got, err = os.ReadFile(path)
	require.NoError(err)
	assert.Equal(t, "much-longer-replacement-payload", string(got))
}

func TestWriteInPlaceRejectsMissingIdentityDirectoryAndValidationFailure(t *testing.T) {
	require := require.New(t)
	dir := t.TempDir()
	require.Error(WriteInPlace(dir, []byte("x"), false, dir, mustLstat(t, dir), nil))

	path := filepath.Join(dir, "config.json")
	require.NoError(os.WriteFile(path, []byte("keep"), 0o600))
	require.ErrorContains(WriteInPlace(path, []byte("x"), false, path, nil, nil), "not an existing regular file")

	valErr := errors.New("not private")
	err := WriteInPlace(path, []byte("overwrite"), false, path, mustLstat(t, path), func(*os.File) error {
		return valErr
	})
	require.ErrorIs(err, valErr)
	got, err := os.ReadFile(path)
	require.NoError(err)
	assert.Equal(t, "keep", string(got))
}

func TestWriteInPlaceSymlinkAndIdentityHandling(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks may require privileges Windows CI lacks")
	}
	require := require.New(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "real.json")
	other := filepath.Join(dir, "other.json")
	link := filepath.Join(dir, "link.json")
	require.NoError(os.WriteFile(target, []byte("orig"), 0o600))
	require.NoError(os.WriteFile(other, []byte("other"), 0o600))
	require.NoError(os.Symlink(target, link))

	targetInfo := mustLstat(t, target)
	otherInfo := mustLstat(t, other)

	// followLink=false refuses symlink.
	require.Error(WriteInPlace(link, []byte("bad"), false, target, targetInfo, nil))
	got, err := os.ReadFile(target)
	require.NoError(err)
	assert.Equal(t, "orig", string(got))

	// followLink=true with retargeted expectation refuses symlink.
	resolvedTarget, err := filepath.EvalSymlinks(target)
	require.NoError(err)
	resolvedOther, err := filepath.EvalSymlinks(other)
	require.NoError(err)
	require.ErrorContains(WriteInPlace(link, []byte("bad"), true, resolvedOther, otherInfo, nil), "retargeted")

	// Changed target identity (e.g., parent symlink retargeted) is refused.
	require.ErrorContains(WriteInPlace(target, []byte("bad"), false, target, otherInfo, nil), "changed identity")
	got, err = os.ReadFile(target)
	require.NoError(err)
	assert.Equal(t, "orig", string(got))

	// followLink=true with matching resolved target and identity succeeds.
	require.NoError(WriteInPlace(link, []byte("updated"), true, resolvedTarget, targetInfo, nil))
	got, err = os.ReadFile(target)
	require.NoError(err)
	assert.Equal(t, "updated", string(got))
}

func TestWriteInPlaceRollsBackOnWriteOrTruncateFailure(t *testing.T) {
	t.Run("write failure restores original bytes", func(t *testing.T) {
		require := require.New(t)
		path := filepath.Join(t.TempDir(), "settings.json")
		require.NoError(os.WriteFile(path, []byte("original-content"), 0o600))

		origWrite := writeFileBytes
		calls := 0
		writeErr := errors.New("injected write error")
		writeFileBytes = func(f *os.File, data []byte) error {
			calls++
			if calls == 1 {
				// Simulate partial write before error.
				_, _ = f.WriteString("part")
				return writeErr
			}
			return origWrite(f, data)
		}
		t.Cleanup(func() { writeFileBytes = origWrite })

		err := WriteInPlace(path, []byte("replacement"), false, path, mustLstat(t, path), nil)
		require.ErrorIs(err, writeErr)
		require.NotErrorIs(err, atomicfile.ErrPublished)
		require.NotErrorIs(err, ErrUncertainState)

		got, readErr := os.ReadFile(path)
		require.NoError(readErr)
		assert.Equal(t, "original-content", string(got))
	})

	t.Run("truncate failure restores original bytes", func(t *testing.T) {
		require := require.New(t)
		path := filepath.Join(t.TempDir(), "settings.json")
		require.NoError(os.WriteFile(path, []byte("original-content"), 0o600))

		origTrunc := truncateFile
		calls := 0
		truncErr := errors.New("injected truncate error")
		truncateFile = func(f *os.File, size int64) error {
			calls++
			if calls == 1 {
				return truncErr
			}
			return origTrunc(f, size)
		}
		t.Cleanup(func() { truncateFile = origTrunc })

		err := WriteInPlace(path, []byte("short"), false, path, mustLstat(t, path), nil)
		require.ErrorIs(err, truncErr)
		require.NotErrorIs(err, atomicfile.ErrPublished)
		require.NotErrorIs(err, ErrUncertainState)

		got, readErr := os.ReadFile(path)
		require.NoError(readErr)
		assert.Equal(t, "original-content", string(got))
	})

	t.Run("truncate failure with rollback failure reports ErrUncertainState", func(t *testing.T) {
		require := require.New(t)
		path := filepath.Join(t.TempDir(), "settings.json")
		require.NoError(os.WriteFile(path, []byte("orig"), 0o600))

		origTrunc := truncateFile
		truncErr := errors.New("injected truncate error")
		truncateFile = func(*os.File, int64) error { return truncErr }
		t.Cleanup(func() { truncateFile = origTrunc })

		err := WriteInPlace(path, []byte("replacement"), false, path, mustLstat(t, path), nil)
		require.ErrorIs(err, ErrUncertainState)
		require.ErrorIs(err, truncErr)
		require.NotErrorIs(err, atomicfile.ErrPublished)
	})

	t.Run("sync failure after complete write reports ErrNotDurable", func(t *testing.T) {
		require := require.New(t)
		path := filepath.Join(t.TempDir(), "settings.json")
		require.NoError(os.WriteFile(path, []byte("old"), 0o600))

		origSync := syncFile
		syncErr := errors.New("injected sync error")
		syncFile = func(*os.File) error { return syncErr }
		t.Cleanup(func() { syncFile = origSync })

		err := WriteInPlace(path, []byte("new-data"), false, path, mustLstat(t, path), nil)
		require.ErrorIs(err, atomicfile.ErrNotDurable)
		require.ErrorIs(err, atomicfile.ErrPublished)
		require.ErrorIs(err, syncErr)

		got, readErr := os.ReadFile(path)
		require.NoError(readErr)
		assert.Equal(t, "new-data", string(got))
	})
}
