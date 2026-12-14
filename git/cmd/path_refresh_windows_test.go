package gitcmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/systempath"
)

func TestRunnerFindsGitAfterRefresh(t *testing.T) {
	if os.Getenv("KIT_GIT_REFRESH_CHILD") == "1" {
		installed := os.Getenv("KIT_GIT_REFRESH_DIR")
		systempath.Read = func() (string, error) { return installed, nil }
		t.Setenv("PATH", t.TempDir())
		runner := New()
		runner.DisableSafeDirectoryForward = true
		cmd := runner.Command(t.Context(), "", "--version")
		require.NoError(t, cmd.Err)
		assert.Equal(t, "git", cmd.Args[0])
		assert.Contains(t, filepath.SplitList(os.Getenv("PATH")), installed)
		require.NoError(t, cmd.Run())
		return
	}
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	executable, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestRunnerFindsGitAfterRefresh$")
	cmd.Env = append(os.Environ(), "KIT_GIT_REFRESH_CHILD=1", "KIT_GIT_REFRESH_DIR="+filepath.Dir(git))
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}
