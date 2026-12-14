package agenthook

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/systempath"
)

func TestSearchHookPathRefresh(t *testing.T) {
	if os.Getenv("KIT_HOOK_REFRESH_CHILD") == "1" {
		installed := os.Getenv("KIT_HOOK_REFRESH_DIR")
		systempath.Read = func() (string, error) { return installed, nil }
		t.Setenv("PATH", t.TempDir())
		require.NoError(t, searchHookPath(t.TempDir(), "kit-hook-refresh.exe"))
		return
	}
	installed := t.TempDir()
	working := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(installed, "kit-hook-refresh.exe"), []byte("fixture"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(working, "kit-hook-refresh.exe"), []byte("fixture"), 0o700))
	executable, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestSearchHookPathRefresh$")
	cmd.Dir = working
	cmd.Env = append(os.Environ(), "KIT_HOOK_REFRESH_CHILD=1", "KIT_HOOK_REFRESH_DIR="+installed)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}
