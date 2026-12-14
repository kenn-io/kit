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
	require.ErrorIs(t, err, os.ErrNotExist)
	for _, addr := range []string{"host", "-option:443", "a b:443", "host:0", "host:65536", "host:abc"} {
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
