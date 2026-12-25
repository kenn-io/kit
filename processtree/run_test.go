package processtree

import (
	"bytes"
	"context"
	"os"
	"os/exec"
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
	cancelable := func(ctx context.Context) (context.Context, context.CancelFunc, bool) {
		ctx, cancel := context.WithCancel(ctx)
		return ctx, cancel, true
	}
	// The deadline leaves the helpers time to start.
	expiring := func(ctx context.Context) (context.Context, context.CancelFunc, bool) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		return ctx, cancel, false
	}
	for _, tc := range []struct {
		name    string
		context func(context.Context) (context.Context, context.CancelFunc, bool)
		options Options
	}{
		{"cancel", cancelable, Options{}},
		{"deadline", expiring, Options{}},
		{"cancel while leaving services running", cancelable, Options{LeaveRunning: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHelpers(t)
			ctx, cancel, byHand := tc.context(t.Context())
			defer cancel()
			cmd := command(ctx, h, programRole)

			done := make(chan error, 1)
			go func() { done <- Run(ctx, cmd, tc.options) }()
			peers := h.accept(t, 2)
			if byHand {
				cancel()
			}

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
	}{
		{"stops the helper", false},
		{"leaves the helper running", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHelpers(t)
			cmd := command(t.Context(), h, exitingRole)
			cmd.WaitDelay = 100 * time.Millisecond //nolint:kennlint // deadlinetest: the held pipe must outlast WaitDelay

			err := Run(t.Context(), cmd, Options{LeaveRunning: tc.leaveRunning})

			require.ErrorIs(t, err, exec.ErrWaitDelay)
			peers := h.accept(t, 2)
			if tc.leaveRunning {
				peers[helperRole].requireRunning(t)
				return
			}
			peers[helperRole].requireGone(t)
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
