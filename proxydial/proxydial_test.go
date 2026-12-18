package proxydial

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func helper(args ...string) Config {
	return Config{ProxyCommand: append([]string{os.Args[0], "-test.run=^TestProxyHelper$", "--"}, args...)}
}

func TestProxyHelper(t *testing.T) {
	if len(os.Args) < 4 || os.Args[2] != "--" {
		return
	}
	switch os.Args[3] {
	case "echo":
		_, _ = io.Copy(os.Stdout, os.Stdin)
	case "args":
		fmt.Fprint(os.Stdout, strings.Join(os.Args[4:], "|"))
	case "buffered":
		_, _ = io.WriteString(os.Stdout, "buffered output")
		if err := os.WriteFile(os.Args[4], nil, 0o600); err != nil {
			os.Exit(5)
		}
	case "fail":
		fmt.Fprint(os.Stderr, strings.Repeat("private", 10000))
		fmt.Fprint(os.Stdout, "final bytes")
		os.Exit(19)
	case "http":
		// The host is deliberately not resolvable. Forward only to the
		// loopback test server and let it verify the requested Host.
		if os.Args[4] != "remote.invalid" {
			os.Exit(2)
		}
		target, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", "127.0.0.1:"+os.Args[5])
		if err != nil {
			os.Exit(3)
		}
		go func() { _, _ = io.Copy(target, os.Stdin) }()
		_, _ = io.Copy(os.Stdout, target)
		_ = target.Close()
	default:
		os.Exit(4)
	}
	os.Exit(0) // Keep the test runner's PASS text off the connection.
}

func dial(t *testing.T, ctx context.Context, cfg Config) net.Conn {
	t.Helper()
	c, err := cfg.DialContext(ctx, "tcp", "[::1]:5432")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, c.Close()) })
	require.NoError(t, c.SetDeadline(time.Now().Add(time.Minute)))
	return c
}

func TestCommandArguments(t *testing.T) {
	cfg := helper("args", "%h", "--port=%p", "%%h", "a b", "$HOME;*")
	c := dial(t, t.Context(), cfg)
	got, err := io.ReadAll(c)
	require.NoError(t, err)
	assert.Equal(t, "::1|--port=5432|%h|a b|$HOME;*", string(got))
}

func TestCommandArgumentsPreserveIPv6Zone(t *testing.T) {
	for _, zone := range []string{"eth0.27", "7"} {
		t.Run(zone, func(t *testing.T) {
			host := "fe80::1%" + zone
			cfg := helper("args", "%h", "%p", "%%h")
			c, err := cfg.DialContext(t.Context(), "tcp", net.JoinHostPort(host, "443"))
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, c.Close()) })
			require.NoError(t, c.SetDeadline(time.Now().Add(time.Minute)))
			got, err := io.ReadAll(c)
			require.NoError(t, err)
			assert.Equal(t, host+"|443|%h", string(got))
		})
	}
}

func TestCanceledDialAndConnectionLifetime(t *testing.T) {
	cfg := helper("echo")
	ctx, cancel := context.WithCancel(t.Context())
	c := dial(t, ctx, cfg)
	cancel()
	other, err := cfg.DialContext(ctx, "tcp", "localhost:5432")
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, other)

	// An established connection survives dial cancellation. Expired
	// deadlines can be reset without losing the stream.
	past := time.Unix(1, 0)
	require.NoError(t, c.SetDeadline(past))
	buf := make([]byte, 4)
	_, err = c.Read(buf)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	_, err = c.Write(buf)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.NoError(t, c.SetDeadline(time.Now().Add(time.Minute)))
	_, err = io.WriteString(c, "ping")
	require.NoError(t, err)
	_, err = io.ReadFull(c, buf)
	require.NoError(t, err)
	assert.Equal(t, "ping", string(buf))

	read := make(chan error, 1)
	go func() {
		_, err := c.Read(buf)
		read <- err
	}()
	require.NoError(t, c.Close())
	require.Error(t, <-read)
	assert.NotNil(t, c.(*conn).cmd.ProcessState, "Close must reap the helper")
}

func TestDelayedReadAfterSuccessfulHelperExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "helper-wrote")
		c := dial(t, t.Context(), helper("buffered", marker))
		// The real child must write and exit. Wait for its outstanding OS
		// operations to finish and the copier to stall on the in-memory pipe
		// before moving the bubble's clock past the helper's WaitDelay.
		synctest.Wait()
		_, err := os.Stat(marker)
		require.NoError(t, err)
		time.Sleep(6 * time.Second)
		got, err := io.ReadAll(c)
		require.NoError(t, err)
		assert.Equal(t, "buffered output", string(got))
	})
}

func TestExitedHelperRejectsWritesWithUnreadOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "helper-wrote")
		c := dial(t, t.Context(), helper("buffered", marker))
		// The fake helper has exited and its output is still backpressured.
		synctest.Wait()
		_, err := os.Stat(marker)
		require.NoError(t, err)

		writes := make(chan [2]error, 1)
		go func() {
			_, firstErr := io.WriteString(c, "first")
			_, secondErr := io.WriteString(c, "second")
			writes <- [2]error{firstErr, secondErr}
		}()
		select {
		case errs := <-writes:
			require.ErrorIs(t, errs[0], io.ErrClosedPipe)
			require.ErrorIs(t, errs[1], io.ErrClosedPipe)
		case <-time.After(time.Second):
			_ = c.Close()
			require.FailNow(t, "write stalled while output remained unread")
		}

		require.NoError(t, c.SetDeadline(time.Now().Add(time.Minute)))
		got, err := io.ReadAll(c)
		require.NoError(t, err)
		assert.Equal(t, "buffered output", string(got))
	})
}

func TestCloseWhileHelperOutputIsUnread(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "helper-wrote")
	c := dial(t, t.Context(), helper("buffered", marker))
	require.Eventually(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, 3*time.Second, 10*time.Millisecond)

	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		require.FailNow(t, "closing an unread helper connection blocked")
	}
}

func TestInheritedStdoutReadTimesOutAfterExit(t *testing.T) {
	stdout, inherited, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = stdout.Close()
		_ = inherited.Close()
	})

	r := &stdoutReader{file: stdout, wait: time.Second}
	read := make(chan error, 1)
	go func() {
		_, err := r.Read(make([]byte, 1))
		read <- err
	}()
	require.Eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.reading
	}, 3*time.Second, 10*time.Millisecond)
	r.processExited()

	select {
	case err := <-read:
		require.ErrorIs(t, err, exec.ErrWaitDelay)
	case <-time.After(3 * time.Second):
		require.FailNow(t, "reading an inherited idle stdout pipe blocked")
	}
}

func TestHelperExit(t *testing.T) {
	c := dial(t, t.Context(), helper("fail"))
	got, err := io.ReadAll(c)
	require.Error(t, err)
	assert.Equal(t, "final bytes", string(got))
	exit, ok := errors.AsType[*exec.ExitError](err)
	require.True(t, ok)
	assert.Equal(t, 19, exit.ExitCode())
	assert.Len(t, exit.Stderr, 4096)
	assert.True(t, strings.HasPrefix(string(exit.Stderr), "private"))
	assert.NotContains(t, err.Error(), "private")
}

func TestInvalidCommandAndDestination(t *testing.T) {
	for _, argv := range [][]string{{""}, {"%h"}, {"helper", "bad\x00arg"}} {
		cfg := Config{ProxyCommand: argv}
		_, err := cfg.Transport()
		require.Error(t, err)
		_, err = cfg.DialContext(t.Context(), "tcp", "localhost:443")
		require.Error(t, err)
	}
	missing := Config{ProxyCommand: []string{filepath.Join(t.TempDir(), "missing")}}
	_, err := missing.DialContext(t.Context(), "tcp", "localhost:443")
	// Windows can report a missing extensionless executable during PATHEXT lookup.
	if !errors.Is(err, exec.ErrNotFound) {
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	for _, addr := range []string{"host", "-option:443", "a b:443", "host:0", "host:65536", "host:abc", "[fe80::1%]:443", "[fe80::1%two words]:443"} {
		_, err := helper("echo").DialContext(t.Context(), "tcp", addr)
		require.Error(t, err, addr)
	}
	_, err = helper("echo").DialContext(t.Context(), "unix", "localhost:443")
	require.Error(t, err)
}

func TestHTTPTransport(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		_, _ = io.WriteString(w, r.Host)
	}))
	t.Cleanup(server.Close)
	address := server.Listener.Addr().String()
	_, port, err := net.SplitHostPort(address)
	require.NoError(t, err)
	direct, err := (Config{}).DialContext(t.Context(), "tcp", address)
	require.NoError(t, err)
	require.NoError(t, direct.Close())
	defaults, err := (Config{}).Transport()
	require.NoError(t, err)
	assert.NotNil(t, defaults.Proxy)

	cfg := helper("http", "%h", "%p")
	tr, err := cfg.Transport()
	require.NoError(t, err)
	assert.Nil(t, tr.Proxy)
	t.Cleanup(tr.CloseIdleConnections)
	cfg.ProxyCommand[0] = "" // The transport owns a snapshot of its config.
	client := &http.Client{Transport: tr, Timeout: time.Minute}
	host := "remote.invalid:" + port
	for range 2 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+host, nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		assert.Equal(t, host, string(body))
	}
}
