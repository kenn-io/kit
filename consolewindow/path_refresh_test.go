package consolewindow

import (
	"errors"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/systempath"
)

func TestCommandContextReportsRefreshError(t *testing.T) {
	if os.Getenv("KIT_CONSOLE_REFRESH_CHILD") == "1" {
		failure := errors.New("refresh failed")
		systempath.ReadOverride = func() (string, error) { return "", failure }
		t.Setenv("PATH", t.TempDir())
		cmd := CommandContext(t.Context(), "kit-missing-console-tool")
		require.ErrorIs(t, cmd.Run(), failure)
		return
	}
	executable, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestCommandContextReportsRefreshError$")
	cmd.Env = append(os.Environ(), "KIT_CONSOLE_REFRESH_CHILD=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}
