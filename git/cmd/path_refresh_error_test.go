package gitcmd

import (
	"errors"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/systempath"
)

func TestGitCommandReportsRefreshError(t *testing.T) {
	if os.Getenv("KIT_GIT_REFRESH_ERROR_CHILD") == "1" {
		failure := errors.New("refresh failed")
		systempath.Read = func() (string, error) { return "", failure }
		t.Setenv("PATH", t.TempDir())
		cmd := gitCommand(t.Context(), true, "--version")
		require.ErrorIs(t, cmd.Run(), failure)
		return
	}
	executable, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestGitCommandReportsRefreshError$")
	cmd.Env = append(os.Environ(), "KIT_GIT_REFRESH_ERROR_CHILD=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}
