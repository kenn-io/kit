//go:build linux

package gitcmd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = master.Close() })

	ptyNum, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	require.NoError(t, err)
	require.NoError(t, unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0))

	slave, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", ptyNum), os.O_RDWR|syscall.O_NOCTTY, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = slave.Close() })
	return master, slave
}

func TestRunnerDetachesFromControllingTerminal(t *testing.T) {
	if os.Getenv("GITCMD_PTY_CHILD") == "1" {
		// Verify this child actually owns a controlling terminal.
		tty, err := os.Open("/dev/tty")
		require.NoError(t, err)
		require.NoError(t, tty.Close())

		dir := t.TempDir()
		base := New()
		base.DisableSafeDirectoryForward = true

		// Non-interactive Git commands must fail immediately when a helper tries
		// to read from /dev/tty instead of stopping on SIGTTIN until timeout.
		for _, tc := range []struct {
			name string
			run  func(ctx context.Context, runner Runner) error
		}{
			{
				name: "Run",
				run: func(ctx context.Context, runner Runner) error {
					_, _, err := runner.Run(ctx, dir, nil, "tty-read")
					return err
				},
			},
			{
				name: "Command",
				run: func(ctx context.Context, runner Runner) error {
					return runner.Command(ctx, dir, "tty-read").Run()
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				runner := base.WithConfig("alias.tty-read", "!exec </dev/tty && read line")
				err := tc.run(t.Context(), runner)
				require.Error(t, err)
				require.NotErrorIs(t, err, context.DeadlineExceeded)
			})
		}

		// Interactive Git commands keep the caller's controlling terminal.
		interactive := base.WithConfig("alias.tty-open", "!exec </dev/tty")
		interactive.TerminalPrompt = true
		_, _, err = interactive.Run(t.Context(), dir, nil, "tty-open")
		require.NoError(t, err)
		return
	}

	_, slave := openPTY(t)
	executable, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestRunnerDetachesFromControllingTerminal$")
	cmd.Env = append(os.Environ(), "GITCMD_PTY_CHILD=1")
	cmd.Stdin = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    0,
	}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}
