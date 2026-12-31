//go:build unix

package gitcmd

import (
	"context"
	"os/exec"
	"syscall"
	"time"

	"go.kenn.io/kit/processtree"
)

// gitCancelGrace gives a canceled Git process group time to remove lock files
// after SIGTERM before SIGKILL stops whatever remains.
const gitCancelGrace = time.Second

func prepareGitCommand(cmd *exec.Cmd, nonInteractive bool) {
	if !nonInteractive {
		return // A prompt needs the terminal's process group.
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	// Start a new session so non-interactive Git and helpers like SSH have no
	// controlling terminal and fail instead of stopping on SIGTTIN. A session
	// leader also leads its own process group, which processtree preserves.
	cmd.SysProcAttr.Setsid = true
	// On Unix, processtree.New allocates no OS resources and Close is a no-op
	// unless Start is called.
	tree, err := processtree.New(cmd)
	if err != nil {
		processtree.KillOnCancel(cmd)
		return
	}
	cmd.Cancel = func() error { return tree.Cancel(gitCancelGrace) }
}

func runGitCommand(ctx context.Context, cmd *exec.Cmd, nonInteractive bool) error {
	if !nonInteractive {
		return cmd.Run()
	}
	return processtree.Run(ctx, cmd, processtree.Options{
		Grace:        gitCancelGrace,
		LeaveRunning: true,
	})
}
