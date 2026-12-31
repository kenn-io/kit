//go:build unix

package gitcmd

import (
	"bufio"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/git/internal/shellquote"
)

const (
	cancelHelperEnv = "GITCMD_CANCEL_HELPER"
	cancelAddrEnv   = "GITCMD_CANCEL_ADDR"
)

func TestGitCancelHelper(t *testing.T) {
	role := os.Getenv(cancelHelperEnv)
	if role == "" {
		return
	}
	if role == "ignore-sigterm" || role == "ignore-sigterm-child" {
		signal.Ignore(syscall.SIGTERM)
	}
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", os.Getenv(cancelAddrEnv))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	if role == "ignore-sigterm" {
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestGitCancelHelper$")
		child.Env = append(os.Environ(), cancelHelperEnv+"=ignore-sigterm-child")
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		require.NoError(t, child.Start())
	}
	_, err = io.WriteString(conn, role+"\n")
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, conn)
}

func startCancelListener(t *testing.T) *net.TCPListener {
	t.Helper()
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, listener.Close()) })
	return listener
}

func acceptCancelPeers(t *testing.T, listener *net.TCPListener, count int) map[string]net.Conn {
	t.Helper()
	peers := make(map[string]net.Conn, count)
	for range count {
		require.NoError(t, listener.SetDeadline(time.Now().Add(30*time.Second)))
		conn, err := listener.Accept()
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetDeadline(time.Now().Add(30*time.Second)))
		line, err := bufio.NewReader(conn).ReadString('\n')
		require.NoError(t, err)
		peers[line[:len(line)-1]] = conn
	}
	return peers
}

func requirePeerClosed(t *testing.T, conn net.Conn) {
	t.Helper()
	var buf [1]byte
	_, err := conn.Read(buf[:])
	require.Error(t, err)
	require.NotErrorIs(t, err, os.ErrDeadlineExceeded, "process is still running")
}

func TestRunnerCancelCleansIndexLock(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	filterCmd := shellquote.Single(executable) + " -test.run=^TestGitCancelHelper$"

	for _, tc := range []struct {
		name string
		run  func(ctx context.Context, runner Runner, dir string, args ...string) error
	}{
		{
			name: "Run",
			run: func(ctx context.Context, runner Runner, dir string, args ...string) error {
				_, _, err := runner.Run(ctx, dir, nil, args...)
				return err
			},
		},
		{
			name: "Command",
			run: func(ctx context.Context, runner Runner, dir string, args ...string) error {
				return runner.Command(ctx, dir, args...).Run()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			setup := New()
			setup.DisableSafeDirectoryForward = true
			_, _, err := setup.Run(t.Context(), repo, nil, "init")
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.txt filter=hold\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(repo, "file.txt"), []byte("hello\n"), 0o600))

			listener := startCancelListener(t)
			runner := setup.WithConfig("filter.hold.clean", filterCmd)
			runner.Env = append(runner.Env,
				cancelHelperEnv+"=hold-filter",
				cancelAddrEnv+"="+listener.Addr().String(),
			)

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				done <- tc.run(ctx, runner, repo, "add", "file.txt")
				close(done)
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})

			peers := acceptCancelPeers(t, listener, 1)
			lockPath := filepath.Join(repo, ".git", "index.lock")
			require.FileExists(t, lockPath, "git add must hold .git/index.lock while running the clean filter")

			cancel()
			runErr := <-done
			if tc.name == "Run" {
				require.ErrorIs(t, runErr, context.Canceled)
			} else {
				require.Error(t, runErr)
			}
			requirePeerClosed(t, peers["hold-filter"])
			assert.NoFileExists(t, lockPath, "canceled git must remove .git/index.lock")

			// A later write must succeed without hitting a stale lock file.
			_, _, err = setup.WithConfig("filter.hold.clean", "cat").Run(t.Context(), repo, nil, "add", "file.txt")
			require.NoError(t, err)
		})
	}
}

func TestRunnerCancelKillsSIGTERMResistantProcessTree(t *testing.T) {
	t.Parallel()
	executable, err := os.Executable()
	require.NoError(t, err)
	aliasCmd := "!" + shellquote.Single(executable) + " -test.run=^TestGitCancelHelper$"

	for _, tc := range []struct {
		name string
		run  func(ctx context.Context, runner Runner, dir string, args ...string) error
	}{
		{
			name: "Run",
			run: func(ctx context.Context, runner Runner, dir string, args ...string) error {
				_, _, err := runner.Run(ctx, dir, nil, args...)
				return err
			},
		},
		{
			name: "Command",
			run: func(ctx context.Context, runner Runner, dir string, args ...string) error {
				return runner.Command(ctx, dir, args...).Run()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			listener := startCancelListener(t)
			runner := New().WithConfig("alias.resist", aliasCmd)
			runner.DisableSafeDirectoryForward = true
			runner.Env = append(runner.Env,
				cancelHelperEnv+"=ignore-sigterm",
				cancelAddrEnv+"="+listener.Addr().String(),
			)

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				done <- tc.run(ctx, runner, t.TempDir(), "resist")
				close(done)
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})

			peers := acceptCancelPeers(t, listener, 2)
			cancel()

			runErr := <-done
			if tc.name == "Run" {
				require.ErrorIs(t, runErr, context.Canceled)
			} else {
				require.Error(t, runErr)
			}
			requirePeerClosed(t, peers["ignore-sigterm"])
			requirePeerClosed(t, peers["ignore-sigterm-child"])
		})
	}
}

func TestRunnerCommandSessionPolicy(t *testing.T) {
	nonInteractive := New().Command(t.Context(), "", "status")
	require.NotNil(t, nonInteractive.SysProcAttr)
	assert.True(t, nonInteractive.SysProcAttr.Setsid, "non-interactive git must start its own session")
	assert.False(t, nonInteractive.SysProcAttr.Setpgid, "Setsid already creates a process group")

	interactiveRunner := New()
	interactiveRunner.TerminalPrompt = true
	interactive := interactiveRunner.Command(t.Context(), "", "fetch")
	if interactive.SysProcAttr != nil {
		assert.False(t, interactive.SysProcAttr.Setsid, "interactive git must keep the caller's terminal session")
		assert.False(t, interactive.SysProcAttr.Setpgid, "interactive git must keep the caller's terminal process group")
	}
}
