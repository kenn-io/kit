package daemon_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
)

func TestListenWithSavedPort(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web.port")
	const auto = "127.0.0.1:0"
	first, err := daemon.ListenWithSavedPort(t.Context(), auto, path, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Close() })
	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, first.Addr().String(), net.JoinHostPort("127.0.0.1", strings.TrimSpace(string(saved))))

	// A configured port must fail if occupied, even without a usable file.
	_, err = daemon.ListenWithSavedPort(t.Context(), first.Addr().String(), "", nil)
	require.ErrorAs(t, err, new(*net.OpError))

	second, err := daemon.ListenWithSavedPort(t.Context(), auto, path, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })
	assert.NotEqual(t, first.Addr().String(), second.Addr().String())

	// Observe the restart request without racing another process for a free port.
	var attempts []string
	listen := func(_ context.Context, network, address string) (net.Listener, error) {
		assert.Equal(t, "tcp", network)
		attempts = append(attempts, address)
		return second, nil
	}
	reused, err := daemon.ListenWithSavedPort(t.Context(), "[::1]:0", path, listen)
	require.NoError(t, err)
	assert.Same(t, second, reused)
	_, port, err := net.SplitHostPort(second.Addr().String())
	require.NoError(t, err)
	assert.Equal(t, []string{"[::1]:" + port}, attempts)
}

func TestListenWithSavedPortInvalidFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web.port")
	require.NoError(t, os.WriteFile(path, []byte("http"), 0o600))
	listen := func(ctx context.Context, network, address string) (net.Listener, error) {
		require.Equal(t, "127.0.0.1:0", address)
		return (&net.ListenConfig{}).Listen(ctx, network, address)
	}
	ln, err := daemon.ListenWithSavedPort(t.Context(), "127.0.0.1:0", path, listen)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, ln.Addr().String(), "127.0.0.1:"+strings.TrimSpace(string(data)))
}

func TestListenWithSavedPortSaveFailureClosesListener(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "web.port")
	var bound net.Listener
	listen := func(ctx context.Context, network, address string) (net.Listener, error) {
		ln, err := (&net.ListenConfig{}).Listen(ctx, network, address)
		require.NoError(t, err)
		bound = ln
		return ln, nil
	}
	ln, err := daemon.ListenWithSavedPort(t.Context(), "127.0.0.1:0", path, listen)
	require.Error(t, err)
	assert.Nil(t, ln)
	require.NotNil(t, bound)
	assert.ErrorIs(t, bound.Close(), net.ErrClosed)
}
