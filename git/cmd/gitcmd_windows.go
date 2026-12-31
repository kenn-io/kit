//go:build windows

package gitcmd

import (
	"context"
	"os/exec"

	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/kit/processtree"
)

func prepareGitCommand(cmd *exec.Cmd, nonInteractive bool) {
	if nonInteractive {
		consolewindow.Hide(cmd)
	}
	processtree.KillOnCancel(cmd)
}

func runGitCommand(_ context.Context, cmd *exec.Cmd, _ bool) error {
	return cmd.Run()
}
