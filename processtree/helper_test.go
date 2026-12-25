package processtree

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The test binary is its own helper program. Every helper dials the test,
// names its role, and echoes until it is stopped or the test hangs up: an
// echo shows it runs, and a closed connection shows it is gone.
const (
	roleEnv    = "KIT_PROCESSTREE_HELPER"
	addressEnv = "KIT_PROCESSTREE_ADDRESS"

	// programRole starts a helper that inherits its output, then waits.
	programRole = "program"
	// exitingRole starts such a helper, then exits.
	exitingRole = "exiting"
	// helperRole only echoes.
	helperRole = "helper"

	testTimeout = 30 * time.Second
)

// helperRoles holds what a role does before it echoes. Platform test files
// add their own.
var helperRoles = map[string]func(net.Conn){}

func TestMain(m *testing.M) {
	if role := os.Getenv(roleEnv); role != "" {
		runHelper(role)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runHelper(role string) {
	conn, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", os.Getenv(addressEnv))
	if err != nil {
		os.Exit(2)
	}
	if prepare := helperRoles[role]; prepare != nil {
		prepare(conn)
	}
	if _, err := io.WriteString(conn, role+"\n"); err != nil {
		os.Exit(2)
	}
	switch role {
	case programRole:
		startHelper(nil)
	case exitingRole:
		// Lets the test tell when this process has been collected.
		_, _ = fmt.Fprintln(conn, os.Getpid())
		startHelper(nil)
		return
	case helperRole:
		// Tells the parent that this process has dialed the test.
		_, _ = io.WriteString(os.Stderr, "ready\n")
	}
	_, _ = io.Copy(conn, conn)
}

// startHelper starts a helper that inherits this process's standard output and
// returns once it has dialed the test.
func startHelper(configure func(*exec.Cmd)) {
	// The helper outlives this function, so it takes no context.
	child := exec.Command(os.Args[0]) //nolint:noctx // fixed current test executable.
	child.Env = append(os.Environ(), roleEnv+"="+helperRole)
	child.Stdout = os.Stdout
	ready, err := child.StderrPipe()
	if err != nil {
		os.Exit(2)
	}
	if configure != nil {
		configure(child)
	}
	if err := child.Start(); err != nil {
		os.Exit(2)
	}
	if _, err := bufio.NewReader(ready).ReadString('\n'); err != nil {
		os.Exit(2)
	}
}

// helpers accepts the connections of one test's helper processes.
type helpers struct {
	listener *net.TCPListener
}

func newHelpers(t *testing.T) helpers {
	t.Helper()
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, listener.Close()) })
	return helpers{listener: listener}
}

// environ makes the test binary run as role.
func (h helpers) environ(role string) []string {
	return append(os.Environ(), roleEnv+"="+role, addressEnv+"="+h.listener.Addr().String())
}

// accept returns the connections of the next processes to dial, by role.
func (h helpers) accept(t *testing.T, count int) map[string]peer {
	t.Helper()
	peers := make(map[string]peer, count)
	for range count {
		require.NoError(t, h.listener.SetDeadline(time.Now().Add(testTimeout)))
		conn, err := h.listener.Accept()
		require.NoError(t, err)
		// Hanging up ends a helper that is still running.
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetDeadline(time.Now().Add(testTimeout)))
		p := peer{conn: conn, lines: bufio.NewReader(conn)}
		role := p.readLine(t)
		peers[role] = p
	}
	return peers
}

type peer struct {
	conn  net.Conn
	lines *bufio.Reader
}

func (p peer) readLine(t *testing.T) string {
	t.Helper()
	line, err := p.lines.ReadString('\n')
	require.NoError(t, err)
	return line[:len(line)-1]
}

func (p peer) requireRunning(t *testing.T) {
	t.Helper()
	_, err := io.WriteString(p.conn, "ping\n")
	require.NoError(t, err)
	require.Equal(t, "ping", p.readLine(t))
}

func (p peer) requireGone(t *testing.T) {
	t.Helper()
	// A killed process ends its connection with EOF or a reset.
	_, err := p.lines.ReadString('\n')
	require.Error(t, err)
	require.NotErrorIs(t, err, os.ErrDeadlineExceeded, "the process is still running")
}

// result waits for a Run call made on another goroutine.
func result(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(testTimeout):
		require.FailNow(t, "Run did not return")
		return nil
	}
}
