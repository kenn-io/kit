package processtree

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"time"
)

// Options changes how [Run] stops a command's process tree.
type Options struct {
	// Grace is how long a canceled program has to end after being asked,
	// before it is killed. Windows has no way to ask, so it kills at once.
	Grace time.Duration
	// LeaveRunning keeps what the program leaves behind when it ends without
	// ctx being done, such as a background service. Canceling still stops
	// everything.
	LeaveRunning bool
}

// Run is cmd.Run, except that ctx ending stops the program and everything it
// started, and that what is still running when the program ends is stopped
// unless opts.LeaveRunning is set. cmd must come from
// consolewindow.CommandContext or exec.CommandContext with the same ctx. Run
// replaces cmd.Cancel; the caller sets cmd.WaitDelay to bound the wait for
// held output. The error is the one cmd.Run would return, including
// [exec.ErrWaitDelay], joined with any cleanup error.
func Run(ctx context.Context, cmd *exec.Cmd, opts Options) (err error) {
	tree, err := New(cmd)
	if err != nil {
		return err
	}
	defer func() { err = withCleanup(err, tree.Close()) }()

	grace := opts.Grace
	if runtime.GOOS == "windows" {
		grace = 0
	}
	cmd.Cancel = func() error { return tree.TerminateWithGrace(grace) }
	if err := tree.Start(); err != nil {
		return err
	}
	// On Windows, a cancel that lands before the program joins its job finds
	// the job empty and stops nothing.
	if runtime.GOOS == "windows" && ctx.Err() != nil {
		err = tree.TerminateWithGrace(0)
	}
	err = withCleanup(tree.Wait(), err)
	if opts.LeaveRunning && ctx.Err() == nil {
		err = withCleanup(err, tree.release())
	}
	return err
}

// withCleanup keeps err itself when cleanup succeeded, so callers can compare
// or type-assert it as they would the error from cmd.Run.
func withCleanup(err, cleanup error) error {
	if cleanup == nil {
		return err
	}
	return errors.Join(err, cleanup)
}
