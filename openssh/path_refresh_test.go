package openssh

import (
	"errors"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/systempath"
)

func TestRunSSHCommandReportsRefreshError(t *testing.T) {
	if os.Getenv("KIT_SSH_REFRESH_CHILD") == "1" {
		failure := errors.New("refresh failed")
		systempath.ReadOverride = func() (string, error) { return "", failure }
		t.Setenv("PATH", t.TempDir())
		code, err := runSSHCommand(t.Context(), "kit-missing-ssh-tool", nil)
		require.Equal(t, -1, code)
		require.ErrorIs(t, err, failure)
		return
	}
	executable, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestRunSSHCommandReportsRefreshError$")
	cmd.Env = append(os.Environ(), "KIT_SSH_REFRESH_CHILD=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}
