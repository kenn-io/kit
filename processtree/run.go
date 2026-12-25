package processtree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"
)

// defaultWaitDelay is cmd.WaitDelay for a caller that set none, so a program
// left holding the output open cannot block Run.
const defaultWaitDelay = time.Second

// Options changes how [Run] stops a command's process tree.
type Options struct {
	// Grace is how long a canceled process tree has to end after SIGTERM
	// before it is killed. A negative Grace counts as zero. Windows ignores it
	// and kills at once.
	Grace time.Duration
	// LeaveRunning keeps what the program leaves behind, such as a background
	// service, unless ctx is done. If cmd's output goes through a pipe, as when
	// cmd.Stdout is a buffer, the service must redirect its own output, or it
	// loses the pipe when Run returns.
	LeaveRunning bool
}

// Run is like cmd.Run, but stops the whole process tree when ctx is done, and
// stops whatever the program leaves running unless opts.LeaveRunning is set.
//
// Create cmd with consolewindow.CommandContext or [exec.CommandContext] and the
// same ctx. Run replaces cmd.Cancel, and sets a zero cmd.WaitDelay to one
// second. It returns the error cmd.Run would, including [exec.ErrWaitDelay],
// joined with any cleanup error.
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
	stop := sync.OnceValue(func() error { return tree.cancel(grace) })
	cmd.Cancel = stop
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = defaultWaitDelay
	}
	if err := tree.Start(); err != nil {
		return err
	}
	// os/exec stops calling cmd.Cancel once the program exits, though what it
	// started may still hold the output open.
	stopped := make(chan struct{})
	unwatch := context.AfterFunc(ctx, func() {
		defer close(stopped)
		_ = stop() // Read below, once Wait returns.
	})
	err = tree.Wait()
	if !unwatch() {
		<-stopped
		// Wait already reports the error when os/exec called stop too.
		if stopErr := stop(); !errors.Is(stopErr, os.ErrProcessDone) && !errors.Is(err, stopErr) {
			err = withCleanup(err, stopErr)
		}
	}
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
