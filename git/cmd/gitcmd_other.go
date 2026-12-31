//go:build !unix && !windows

package gitcmd

import (
	"context"
	"os/exec"
)

func prepareGitCommand(*exec.Cmd, bool) {}

func runGitCommand(_ context.Context, cmd *exec.Cmd, _ bool) error {
	return cmd.Run()
}
