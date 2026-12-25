// Package processtree stops a program together with everything it started.
//
// [Run] runs a command and stops its process tree when the context is done.
// Use [Tree] to start, wait for, and stop the command yourself. The tree is a
// Job Object on Windows and a process group on Linux and macOS, where a helper
// that moves to its own process group is not stopped.
//
// After a cancel, Run returns within [Options.Grace] plus cmd.WaitDelay. A
// zero Grace kills at once, and Run treats a zero WaitDelay as one second.
//
// On Linux and macOS, Ctrl-C in the terminal does not reach the tree, so cancel
// ctx on interrupt, for example with [os/signal.NotifyContext]. The program and
// its helpers cannot prompt on the terminal.
//
// Send output to cmd.Stdout and cmd.Stderr, not to StdoutPipe or StderrPipe,
// which WaitDelay does not reliably close.
//
// Use [KillOnCancel] for a command that other code starts.
package processtree

import (
	"errors"
	"os"
	"os/exec"
	"time"
)

// Tree is one command and the processes it starts.
//
// The cancel that [exec.CommandContext] sets kills only the program. To stop
// the whole tree when a context ends, create cmd with exec.CommandContext, and
// before Start set cmd.WaitDelay and set cmd.Cancel to return
// [os.ErrProcessDone] when Alive reports false, and otherwise to call
// TerminateWithGrace.
//
// os/exec stops calling cmd.Cancel once the program exits, so a context that
// ends after that does not reach a helper, even one holding the output open. To
// cover this, also run the same function with [context.AfterFunc] until Wait
// returns, and let a call already running finish before Close. Or use [Run],
// which does this.
type Tree struct {
	cmd      *exec.Cmd
	platform platformTree
}

// New prepares cmd to start in its own process tree, changing cmd.SysProcAttr.
// Call Close whenever New succeeds, even if Start fails.
func New(cmd *exec.Cmd) (*Tree, error) {
	platform, err := newPlatformTree(cmd)
	if err != nil {
		return nil, err
	}
	return &Tree{cmd: cmd, platform: platform}, nil
}

// Start starts the command, placing it in the tree before it can start other
// processes.
func (t *Tree) Start() error {
	return t.platform.start(t.cmd)
}

// Wait is cmd.Wait: it waits for the command and its output copying, not for the
// rest of the tree.
func (t *Tree) Wait() error {
	return t.cmd.Wait()
}

// Alive reports whether any process in the tree is still running, even if the
// command itself has exited. On Linux and macOS, an exited command counts as
// running until it has been waited for.
func (t *Tree) Alive() bool {
	return t.platform.alive(t.cmd)
}

// Close kills whatever is still running in the tree and releases its resources.
// Do not call Alive or TerminateWithGrace after Close.
func (t *Tree) Close() error {
	return t.platform.close()
}

// release makes a later Close leave whatever is still running.
func (t *Tree) release() error {
	return t.platform.release()
}

// TerminateWithGrace sends the tree SIGTERM, waits up to grace for it to end,
// then kills what is left. Windows sends no signal, so the tree gets grace to
// end by itself.
//
// On Linux and macOS, call it while Wait is running in another goroutine. An
// exited command that has not been waited for counts as running, so the call
// would take the full grace, except on macOS when nothing in the group was
// still running as the call began.
func (t *Tree) TerminateWithGrace(grace time.Duration) error {
	if err := t.cancel(grace); !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}

// cancel is TerminateWithGrace as cmd.Cancel wants it: it returns
// [os.ErrProcessDone] when nothing was left to stop, so os/exec keeps the
// result of a program that had already exited.
func (t *Tree) cancel(grace time.Duration) error {
	return terminateWithGrace(
		func() error { return t.platform.terminate(t.cmd) },
		func() bool { return t.platform.alive(t.cmd) },
		func() error { return t.platform.kill(t.cmd) },
		grace,
	)
}

func terminateWithGrace(
	terminate func() error,
	alive func() bool,
	kill func() error,
	grace time.Duration,
) error {
	var errs []error
	if err := terminate(); errors.Is(err, os.ErrProcessDone) {
		return err
	} else if err != nil {
		errs = append(errs, err)
	}
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) && alive() {
		time.Sleep(10 * time.Millisecond)
	}
	if alive() {
		if err := kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
