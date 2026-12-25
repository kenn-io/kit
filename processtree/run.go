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
// second. Its error wraps the one cmd.Run would return, including
// [exec.ErrWaitDelay], and any cleanup error. Unlike cmd.Run, it returns
// ctx.Err() rather than nil when ctx ends after the program exits and Run stops
// what it left running.
func Run(ctx context.Context, cmd *exec.Cmd, opts Options) (err error) {
	// Refuse before cmd.Cancel is replaced, so a running command stays cancelable.
	if cmd.Process != nil {
		return errors.New("exec: already started")
	}
	tree, err := New(cmd)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, tree.Close()) }()

	grace := opts.Grace
	if runtime.GOOS == "windows" {
		grace = 0
	}
	stop := sync.OnceValue(func() error { return tree.Cancel(grace) })
	cmd.Cancel = stop
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = defaultWaitDelay
	}
	if err := tree.Start(); err != nil {
		return err
	}
	// os/exec stops calling cmd.Cancel once the program exits, though what it
	// started may still hold the output open.
	stopped := make(chan error)
	// Close kills, and reports, whatever this could not stop.
	unwatch := context.AfterFunc(ctx, func() { stopped <- stop() })
	err = tree.Wait()
	if !unwatch() && !errors.Is(<-stopped, os.ErrProcessDone) && err == nil {
		err = ctx.Err() // The output may be cut off.
	}
	if opts.LeaveRunning && ctx.Err() == nil {
		err = errors.Join(err, tree.release())
	}
	return err
}
