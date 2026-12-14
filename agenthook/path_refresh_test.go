package agenthook

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/systempath"
)

func TestSearchHookPathDoesNotRefreshExistingExecutable(t *testing.T) {
	dir := t.TempDir()
	name := "kit-hook-existing.exe"
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0o700))
	t.Setenv("PATH", dir)
	read := systempath.Read
	reads := 0
	systempath.Read = func() (string, error) { reads++; return "", nil }
	t.Cleanup(func() { systempath.Read = read })

	require.NoError(t, searchHookPath(t.TempDir(), name))
	require.Zero(t, reads, "an executable already on PATH should not refresh the environment")
}
