//go:build !windows

package processtree

import (
	"context"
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

func TestRunStopsAProgramGivenAProcessGroup(t *testing.T) {
	h := newHelpers(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := command(ctx, h, programRole)
	cmd.SysProcAttr = &syscall.SysProcAttr{Pgid: syscall.Getpgrp()}
	// The default bound, so a program that outlives the cancel is still reaped.
	cmd.WaitDelay = 0

	done := make(chan error, 1)
	go func() { done <- Run(ctx, cmd, Options{}) }()
	peers := h.accept(t, 2)
	cancel()

	require.Error(t, result(t, done))
	peers[programRole].requireGone(t)
	peers[helperRole].requireGone(t)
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
