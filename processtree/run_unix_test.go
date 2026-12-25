//go:build !windows

package processtree

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	ossignal "os/signal"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	// escapingRole starts a helper in its own session, then waits.
	escapingRole = "escaping"
	// cleaningRole reports its cleanup when asked to end.
	cleaningRole = "cleaning"
)

func init() {
	helperRoles[escapingRole] = func(net.Conn) {
		startHelper(func(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} })
	}
	helperRoles[cleaningRole] = func(conn net.Conn) {
		asked := make(chan os.Signal, 1)
		ossignal.Notify(asked, syscall.SIGTERM)
		go func() {
			<-asked
			_, _ = io.WriteString(conn, "cleaned up\n")
			os.Exit(0)
		}()
	}
}

// requireCollected returns once the process has been waited for.
func requireCollected(t *testing.T, pid int) {
	t.Helper()
	require.Eventually(t, func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	}, testTimeout, time.Millisecond)
}

func TestRunReturnsWithinWaitDelayOfAHelperItCannotStop(t *testing.T) {
	h := newHelpers(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := command(ctx, h, escapingRole)
	cmd.WaitDelay = 100 * time.Millisecond //nolint:kennlint // deadlinetest: the held pipe must outlast WaitDelay

	done := make(chan error, 1)
	go func() { done <- Run(ctx, cmd, Options{}) }()
	peers := h.accept(t, 2)
	cancel()

	require.Error(t, result(t, done))
	peers[escapingRole].requireGone(t)
	peers[helperRole].requireRunning(t)
}

func TestRunLetsACanceledProgramCleanUp(t *testing.T) {
	h := newHelpers(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := command(ctx, h, cleaningRole)

	done := make(chan error, 1)
	go func() { done <- Run(ctx, cmd, Options{Grace: testTimeout}) }()
	program := h.accept(t, 1)[cleaningRole]
	cancel()

	require.ErrorIs(t, result(t, done), context.Canceled)
	require.Equal(t, "cleaned up", program.readLine(t))
}
