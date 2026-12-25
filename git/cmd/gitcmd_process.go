//go:build aix || android || darwin || dragonfly || freebsd || illumos || ios || linux || netbsd || openbsd || solaris || windows

package gitcmd

import (
	"os/exec"
	"runtime"

	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/kit/processtree"
)

func prepareGitCommand(cmd *exec.Cmd, nonInteractive bool) {
	if nonInteractive {
		consolewindow.Hide(cmd)
	} else if runtime.GOOS != "windows" {
		return // A prompt needs the terminal's process group.
	}
	processtree.KillOnCancel(cmd)
}
