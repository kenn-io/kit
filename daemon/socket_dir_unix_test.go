//go:build unix

package daemon

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHTTPClientRefusesSocketThatOthersCanPlant(t *testing.T) {
	dir, err := os.MkdirTemp("", "kit-sock-") //nolint:usetesting // t.TempDir can be too long for a socket path.
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	endpoint := Endpoint{Network: NetworkUnix, Address: filepath.Join(dir, "d.sock")}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", endpoint.Address)
	require.NoError(t, err)
	server := &http.Server{Handler: http.NotFoundHandler()} //nolint:gosec // Test server without clients that stall.
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	get := func() error {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint.BaseURL(), nil)
		require.NoError(t, err)
		response, err := endpoint.HTTPClient(HTTPClientOptions{DisableKeepAlives: true}).Do(request)
		if err != nil {
			return err
		}
		return response.Body.Close()
	}

	require.NoError(t, os.Chmod(dir, 0o755))
	require.NoError(t, get(), "others can read the folder but not place a socket")
	require.NoError(t, os.Chmod(dir, 0o777))
	require.ErrorContains(t, get(), "writable by other users")
	require.NoError(t, validateSocketDir("/"), "a folder of root is fine")
}
