package processtree

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/consolewindow"
)

// command runs the test binary as role, capturing its output through a pipe
// that every process it starts inherits.
func command(ctx context.Context, h helpers, role string) *exec.Cmd {
	cmd := consolewindow.CommandContext(ctx, os.Args[0])
	cmd.Env = h.environ(role)
	cmd.Stdout = &bytes.Buffer{}
	cmd.WaitDelay = 2 * testTimeout
	return cmd
}

func TestRunStopsWhatTheProgramStarted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options Options
	}{
		{"cancel", Options{}},
		{"cancel while leaving services running", Options{LeaveRunning: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHelpers(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cmd := command(ctx, h, programRole)

			done := make(chan error, 1)
			go func() { done <- Run(ctx, cmd, tc.options) }()
			peers := h.accept(t, 2)
			cancel()

			require.Error(t, result(t, done))
			peers[programRole].requireGone(t)
			peers[helperRole].requireGone(t)
		})
	}
}

func TestRunAfterTheProgramExitsWhileAHelperHoldsItsOutput(t *testing.T) {
	for _, tc := range []struct {
		name         string
		leaveRunning bool
		waitDelay    time.Duration
	}{
		{"leaves the helper running", true, 100 * time.Millisecond}, //nolint:kennlint // deadlinetest: the held pipe must outlast WaitDelay
		{"bounds the wait when the caller set none", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHelpers(t)
			cmd := command(t.Context(), h, exitingRole)
			cmd.WaitDelay = tc.waitDelay

			done := make(chan error, 1)
			go func() { done <- Run(t.Context(), cmd, Options{LeaveRunning: tc.leaveRunning}) }()
			peers := h.accept(t, 2)

			require.ErrorIs(t, result(t, done), exec.ErrWaitDelay)
			if tc.leaveRunning {
				peers[helperRole].requireRunning(t)
				return
			}
			peers[helperRole].requireGone(t)
		})
	}
}

func TestRunStopsAHelperWhenCanceledAfterTheProgramExited(t *testing.T) {
	h := newHelpers(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := command(ctx, h, exitingRole)

	done := make(chan error, 1)
	go func() { done <- Run(ctx, cmd, Options{LeaveRunning: true}) }()
	peers := h.accept(t, 2)
	pid, err := strconv.Atoi(peers[exitingRole].readLine(t))
	require.NoError(t, err)
	peers[exitingRole].requireGone(t)
	// Until Run has collected the program, os/exec would stop the tree itself.
	requireCollected(t, pid)
	cancel()

	require.ErrorIs(t, result(t, done), context.Canceled)
	peers[helperRole].requireGone(t)
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestAProgramCanceledWhileItStartsIsStopped(t *testing.T) {
	run := func(ctx context.Context, cmd *exec.Cmd) error { return Run(ctx, cmd, Options{}) }
	// A caller that runs the tree itself wires its own cancel.
	byTree := func(_ context.Context, cmd *exec.Cmd) (err error) {
		tree, err := New(cmd)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, tree.Close()) }()
		cmd.Cancel = func() error { return tree.Cancel(0) }
		if err := tree.Start(); err != nil {
			return err
		}
		return tree.Wait()
	}
	for _, tc := range []struct {
		name string
		run  func(context.Context, *exec.Cmd) error
	}{
		{"by Run", run},
		{"by a Tree caller", byTree},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHelpers(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cmd := command(ctx, h, helperRole)
			// os/exec reads the input as soon as the process exists.
			cmd.Stdin = readerFunc(func([]byte) (int, error) {
				cancel()
				return 0, io.EOF
			})

			done := make(chan error, 1)
			go func() { done <- tc.run(ctx, cmd) }()

			var exit *exec.ExitError
			require.ErrorAs(t, result(t, done), &exit)
		})
	}
}

func TestTreeAliveWhileDescendantOutlivesProcess(t *testing.T) {
	h := newHelpers(t)
	cmd := command(t.Context(), h, exitingRole)
	cmd.Stdout = nil
	tree, err := New(cmd)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, tree.Close()) })

	require.NoError(t, tree.Start())
	require.NoError(t, tree.Wait())

	require.True(t, tree.Alive(), "the descendant should keep the tree alive after its parent exits")
}

func TestStartingAStartedCommandLeavesItRunning(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(*testing.T, *exec.Cmd) (again func() error)
	}{
		{"Run", func(t *testing.T, cmd *exec.Cmd) func() error {
			t.Helper()
			require.NoError(t, cmd.Start())
			return func() error { return Run(t.Context(), cmd, Options{}) }
		}},
		{"Tree.Start", func(t *testing.T, cmd *exec.Cmd) func() error {
			t.Helper()
			tree, err := New(cmd)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, tree.Close()) })
			require.NoError(t, tree.Start())
			return tree.Start
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHelpers(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cmd := command(ctx, h, helperRole)
			again := tc.start(t, cmd)
			// The error is expected: the test cancels the helper.
			t.Cleanup(func() { _ = cmd.Wait() })
			helper := h.accept(t, 1)[helperRole]

			require.ErrorContains(t, again(), "already started")

			helper.requireRunning(t)
			cancel()
			helper.requireGone(t)
		})
	}
}

func TestKillOnCancelKeepsTheCancelOfAStartedCommand(t *testing.T) {
	h := newHelpers(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := command(ctx, h, helperRole)
	require.NoError(t, cmd.Start())
	// The error is expected: the test cancels the helper.
	t.Cleanup(func() { _ = cmd.Wait() })
	helper := h.accept(t, 1)[helperRole]

	KillOnCancel(cmd)
	cancel()

	helper.requireGone(t)
}

func TestKillOnCancelStopsWhatTheProgramStarted(t *testing.T) {
	h := newHelpers(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := command(ctx, h, programRole)
	KillOnCancel(cmd)
	require.NoError(t, cmd.Start())
	peers := h.accept(t, 2)
	cancel()

	require.Error(t, cmd.Wait())
	peers[programRole].requireGone(t)
	peers[helperRole].requireGone(t)
}
