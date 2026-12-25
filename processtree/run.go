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
	// Grace is how long a canceled process tree has to end after SIGTERM
	// before it is killed. Windows ignores it and kills at once.
	Grace time.Duration
	// LeaveRunning keeps what the program leaves behind, such as a background
	// service, unless ctx is done.
	LeaveRunning bool
}

// Run is like cmd.Run, but stops the whole process tree when ctx is done, and
// stops whatever the program leaves running unless opts.LeaveRunning is set.
//
// Create cmd with consolewindow.CommandContext or [exec.CommandContext] and the
// same ctx. Run replaces cmd.Cancel. It returns the error cmd.Run would,
// including [exec.ErrWaitDelay], joined with any cleanup error.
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
