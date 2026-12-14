package pathenv

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/internal/systempath"
)

func setupRead(t *testing.T, read func() (string, error)) {
	t.Helper()
	original := systempath.Read
	systempath.Read = read
	lastRefresh = time.Time{}
	t.Cleanup(func() { systempath.Read = original; lastRefresh = time.Time{} })
}

func TestLookPathFindsNewTool(t *testing.T) {
	startup := t.TempDir()
	installed := t.TempDir()
	name := "kit-pathenv-test"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	file := filepath.Join(installed, name)
	require.NoError(t, os.WriteFile(file, []byte("fixture"), 0o700))
	existing := filepath.Join(startup, name)
	require.NoError(t, os.WriteFile(existing, []byte("fixture"), 0o700))
	t.Setenv("PATH", startup)
	reads := 0
	setupRead(t, func() (string, error) { reads++; return installed, nil })
	got, err := LookPath(name)
	require.NoError(t, err)
	assert.Equal(t, existing, got)
	assert.Zero(t, reads)
	require.NoError(t, os.Remove(existing))
	got, err = LookPath(name)
	require.NoError(t, err)
	assert.Equal(t, file, got)
	assert.Equal(t, []string{startup, installed}, filepath.SplitList(os.Getenv("PATH")))
}

func TestRefreshDeduplicatesEntries(t *testing.T) {
	entry := filepath.Join(t.TempDir(), "Tools")
	added := filepath.Join(t.TempDir(), "Added")
	newEntry := filepath.Join(t.TempDir(), "New")
	entries := []string{entry, added, newEntry}
	quoted := ""
	if runtime.GOOS == "windows" {
		quotedEntry := filepath.Join(t.TempDir(), "tools;shared")
		quoted = string(os.PathListSeparator) + `"` + quotedEntry + `"`
		entries = append(entries, quotedEntry)
	}
	t.Setenv("PATH", entry)
	setupRead(t, func() (string, error) {
		require.NoError(t, os.Setenv("PATH", entry+string(os.PathListSeparator)+added))
		return strings.ToUpper(entry) + string(os.PathSeparator) + string(os.PathListSeparator) + newEntry + string(os.PathListSeparator) + newEntry + quoted, nil
	})
	require.NoError(t, RefreshPath())
	assert.Equal(t, entries, filepath.SplitList(os.Getenv("PATH")))
}

func TestRefreshThrottleAndErrors(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		reads := 0
		failure := errors.New("read failed")
		setupRead(t, func() (string, error) { reads++; return "", failure })
		_, err := LookPath("kit-missing-tool")
		require.ErrorIs(t, err, exec.ErrNotFound)
		require.ErrorIs(t, err, failure)
		_, err = LookPath("kit-other-missing-tool")
		require.ErrorIs(t, err, exec.ErrNotFound)
		assert.Equal(t, 1, reads)
		time.Sleep(2 * time.Second)
		_, err = LookPath("kit-missing-tool")
		require.ErrorIs(t, err, exec.ErrNotFound)
		require.ErrorIs(t, err, failure)
		assert.Equal(t, 2, reads)
		require.ErrorIs(t, RefreshPath(), failure)
		assert.Equal(t, 3, reads)
	})
}
