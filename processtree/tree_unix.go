//go:build !windows

package processtree

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

type platformTree struct {
	pgid int
}

// KillOnCancel makes canceling cmd's context kill its whole process group. Call
// it before cmd.Start, on a cmd from [exec.CommandContext]. What the program
// leaves after exiting by itself keeps running. It does nothing to a command
// that has started a process.
func KillOnCancel(cmd *exec.Cmd) {
	if cmd.Process != nil {
		return
	}
	tree, _ := newPlatformTree(cmd) // It cannot fail here.
	cmd.Cancel = func() error { return tree.kill(cmd) }
}

func newPlatformTree(cmd *exec.Cmd) (platformTree, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	// Setsid already starts a new group, and Setpgid on top of it fails.
	if !cmd.SysProcAttr.Setsid {
		cmd.SysProcAttr.Setpgid, cmd.SysProcAttr.Pgid = true, 0
	}
	return platformTree{}, nil
}

func (t *platformTree) start(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	t.pgid = cmd.Process.Pid
	return nil
}

func (t *platformTree) close() error {
	if t.pgid == 0 {
		return nil
	}
	pgid := t.pgid
	t.pgid = 0
	if err := signal(-pgid, syscall.SIGKILL); !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}

func (t *platformTree) release() error {
	t.pgid = 0
	return nil
}

func (*platformTree) terminate(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return signal(-cmd.Process.Pid, syscall.SIGTERM)
}

func (*platformTree) kill(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return signal(-cmd.Process.Pid, syscall.SIGKILL)
}

func (*platformTree) alive(cmd *exec.Cmd) bool {
	if cmd.Process == nil {
		return false
	}
	err := syscall.Kill(-cmd.Process.Pid, 0)
	if err == nil {
		return true
	}
	return !errors.Is(err, syscall.ESRCH)
}

func signal(pid int, sig syscall.Signal) error {
	err := syscall.Kill(pid, sig)
	if errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) && groupExited(-pid) {
		return os.ErrProcessDone
	}
	return err
}
