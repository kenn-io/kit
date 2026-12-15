package gitcmd

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/systempath"
)

func TestGitCommandRefresh(t *testing.T) {
	if scenario := os.Getenv("KIT_GIT_REFRESH_CHILD"); scenario != "" {
		t.Setenv("PATH", t.TempDir())
		switch scenario {
		case "finds git":
			systempath.ReadOverride = func() (string, error) { return os.Getenv("KIT_GIT_REFRESH_DIR"), nil }
			runner := New()
			runner.DisableSafeDirectoryForward = true
			cmd := runner.Command(t.Context(), "", "--version")
			require.NoError(t, cmd.Err)
			require.NoError(t, cmd.Run())
		case "reports read error":
			failure := errors.New("refresh failed")
			systempath.ReadOverride = func() (string, error) { return "", failure }
			cmd := gitCommand(t.Context(), true, "--version")
			require.ErrorIs(t, cmd.Run(), failure)
		}
		return
	}
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	executable, err := os.Executable()
	require.NoError(t, err)
	for _, scenario := range []string{"finds git", "reports read error"} {
		t.Run(scenario, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestGitCommandRefresh$")
			cmd.Env = append(os.Environ(), "KIT_GIT_REFRESH_CHILD="+scenario, "KIT_GIT_REFRESH_DIR="+filepath.Dir(git))
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
		})
	}
}
