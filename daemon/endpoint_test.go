package daemon_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"golang.org/x/net/http/httpproxy"
)

func TestLocalBaseURL(t *testing.T) {
	cases := []struct {
		name, network, address, want, hostname, wantErr string
		checkProxy, proxied, wildcard                   bool
	}{
		{name: "ipv4 wildcard", network: daemon.NetworkTCP, address: "0.0.0.0:8080", want: "http://127.0.0.1:8080", checkProxy: true, wildcard: true},
		{name: "ipv6 wildcard", network: daemon.NetworkTCP, address: "[::]:8080", want: "http://[::1]:8080", checkProxy: true, wildcard: true},
		{name: "empty host", network: daemon.NetworkTCP, address: ":8080", want: "http://127.0.0.1:8080"},
		{name: "ipv4 loopback", network: daemon.NetworkTCP, address: "127.0.0.1:9", want: "http://127.0.0.1:9"},
		{name: "ipv6 loopback", network: daemon.NetworkTCP, address: "[::1]:9", want: "http://[::1]:9"},
		{name: "hostname", network: daemon.NetworkTCP, address: "localhost:9", want: "http://localhost:9"},
		{name: "ipv4 explicit", network: daemon.NetworkTCP, address: "10.0.0.1:9", want: "http://10.0.0.1:9", checkProxy: true, proxied: true},
		{name: "ipv6 explicit", network: daemon.NetworkTCP, address: "[fd00::1]:9", want: "http://[fd00::1]:9"},
		{name: "ipv6 zone", network: daemon.NetworkTCP, address: "[fe80::1%en0]:9", want: "http://[fe80::1%25en0]:9", hostname: "fe80::1%en0"},
		{name: "ipv6 zone with space", network: daemon.NetworkTCP, address: "[fe80::1%en 0]:9", want: "http://[fe80::1%25en%200]:9", hostname: "fe80::1%en 0"},
		{name: "unix", network: daemon.NetworkUnix, address: "/tmp/example.sock", wantErr: "requires a TCP endpoint"},
		{name: "missing port", network: daemon.NetworkTCP, address: "0.0.0.0", wantErr: "invalid TCP endpoint address"},
	}
	proxy := (&httpproxy.Config{HTTPProxy: "http://proxy.invalid:3128"}).ProxyFunc()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ep := daemon.Endpoint{Network: tc.network, Address: tc.address}
			got, err := ep.LocalBaseURL()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			parsed, err := url.Parse(got)
			require.NoError(t, err)
			if tc.hostname != "" {
				assert.Equal(t, tc.hostname, parsed.Hostname())
			}
			if tc.wildcard {
				assert.Equal(t, "http://"+tc.address, ep.BaseURL())
			}
			if tc.checkProxy {
				u, err := url.Parse(got + "/mcp")
				require.NoError(t, err)
				selected, err := proxy(u)
				require.NoError(t, err)
				if tc.proxied {
					require.NotNil(t, selected)
					assert.Equal(t, "http://proxy.invalid:3128", selected.String())
				} else {
					assert.Nil(t, selected)
				}
			}
		})
	}
}

func TestParseEndpointDefaultTCP(t *testing.T) {
	assert := assert.New(t)

	ep, err := daemon.ParseEndpoint("", daemon.ParseEndpointOptions{
		DefaultTCPAddress: "127.0.0.1:7373",
		TCPPolicy:         daemon.RequireLoopback,
	})
	require.NoError(t, err)
	assert.Equal(daemon.NetworkTCP, ep.Network)
	assert.Equal("127.0.0.1:7373", ep.Address)
	assert.Equal("http://127.0.0.1:7373", ep.BaseURL())
	assert.Equal(7373, ep.Port())
}

func TestParseEndpointRejectsPublicTCPWhenPolicyRequiresNonPublic(t *testing.T) {
	_, err := daemon.ParseEndpoint("8.8.8.8:80", daemon.ParseEndpointOptions{
		TCPPolicy: daemon.RequireNonPublic,
	})
	require.Error(t, err)
}

func TestParseEndpointAndPoliciesRejectNonNumericPorts(t *testing.T) {
	bad := []string{
		"127.0.0.1:80@other.example",
		"127.0.0.1:http",
		"127.0.0.1:70000",
		"127.0.0.1:-1",
		"127.0.0.1:",
		"127.0.0.1:80/path",
	}
	for _, raw := range bad {
		t.Run(raw, func(t *testing.T) {
			_, err := daemon.ParseEndpoint(raw, daemon.ParseEndpointOptions{})
			require.Error(t, err)
			_, err = daemon.ParseEndpoint(raw, daemon.ParseEndpointOptions{TCPPolicy: daemon.RequireLoopback})
			require.Error(t, err)
			require.Error(t, daemon.RequireLoopback(raw))
			require.Error(t, daemon.RequireNonPublic(raw))
		})
	}
}

func TestProofRejectsNonLiteralTCPAddresses(t *testing.T) {
	proof, err := daemon.NewProof([]byte("test-daemon-proof-key"))
	require.NoError(t, err)
	cases := []struct {
		addr    string
		wantErr string
	}{
		{addr: "localhost:7373", wantErr: "must use a literal IP"},
		{addr: "127.0.0.1:80@other.example", wantErr: "invalid daemon proof tcp address"},
	}
	for _, tc := range cases {
		rec := daemon.NewRuntimeRecord("kitd", "v1", daemon.Endpoint{Network: daemon.NetworkTCP, Address: tc.addr})
		_, err = proof.NewPingHandler(rec)
		require.ErrorContains(t, err, tc.wantErr, "NewPingHandler must reject %q", tc.addr)
		_, err = proof.Probe(t.Context(), rec, daemon.ProbeOptions{})
		require.ErrorContains(t, err, tc.wantErr, "Probe must reject %q", tc.addr)
	}
}

func TestRequireNonPublicAllowsCGNAT(t *testing.T) {
	require.NoError(t, daemon.RequireNonPublic("100.64.0.1:7777"))
}

func TestRequireNonPublicAllowsLocalhost(t *testing.T) {
	require.NoError(t, daemon.RequireNonPublic("localhost:7777"))
}

func TestParseEndpointUnixDefault(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "daemon.sock")
	ep, err := daemon.ParseEndpoint("unix://", daemon.ParseEndpointOptions{
		DefaultUnixPath: socketPath,
	})
	require.NoError(t, err)
	assert.True(t, ep.IsUnix())
	assert.Equal(t, "unix://"+socketPath, ep.ConfigAddress())
}

func TestUnixHTTPClientDialsSocket(t *testing.T) {
	require := require.New(t)

	socketDir, err := os.MkdirTemp("", "kitd") //nolint:usetesting // unix socket paths must stay short, so the test needs a fixed OS temp root
	require.NoError(err)
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	socketPath := filepath.Join(socketDir, "daemon.sock")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socketPath)
	require.NoError(err)
	t.Cleanup(func() {
		_ = listener.Close()
		_ = os.Remove(socketPath)
	})

	server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "ok")
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Shutdown(context.WithoutCancel(t.Context())) })

	ep := daemon.Endpoint{Network: daemon.NetworkUnix, Address: socketPath}
	client := ep.HTTPClient(daemon.HTTPClientOptions{})
	transport, ok := client.Transport.(*http.Transport)
	require.True(ok)
	tcpTransport, ok := (daemon.Endpoint{Network: daemon.NetworkTCP, Address: "127.0.0.1:7373"}).HTTPClient(daemon.HTTPClientOptions{}).Transport.(*http.Transport)
	require.True(ok)
	assert.Positive(t, transport.IdleConnTimeout, "Unix HTTPClient must expire idle connections")
	assert.Equal(t, tcpTransport.IdleConnTimeout, transport.IdleConnTimeout)
	assert.Positive(t, transport.MaxIdleConns)
	assert.Equal(t, tcpTransport.MaxIdleConns, transport.MaxIdleConns)

	resp, err := doRequest(t, client, http.MethodGet, ep.BaseURL(), "", nil)
	require.NoError(err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestTCPHTTPClientBypassesEnvironmentProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")

	ep := daemon.Endpoint{Network: daemon.NetworkTCP, Address: "10.0.0.1:7373"}
	client := ep.HTTPClient(daemon.HTTPClientOptions{})
	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Nil(t, transport.Proxy)
}

func TestDefaultSocketPathCreatesPrivateTempFallback(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	service := fmt.Sprintf("kitdtest%d", os.Getpid())
	t.Setenv("TMPDIR", "/tmp")
	t.Setenv("XDG_RUNTIME_DIR", "")

	socketPath := daemon.DefaultSocketPath(service)
	require.NotEmpty(socketPath)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(socketPath)) })
	assert.Equal(filepath.Join(filepath.Dir(socketPath), "daemon.sock"), socketPath)

	info, err := os.Stat(filepath.Dir(socketPath))
	require.NoError(err)
	assert.True(info.IsDir())
	if runtime.GOOS != "windows" {
		assert.Zero(info.Mode().Perm() & 0o077)
	}
}

func TestDefaultSocketPathRejectsPathLikeServiceNames(t *testing.T) {
	cases := map[string]string{
		"current-directory": ".",
		"parent-directory":  "..",
		"slash":             "bad/service",
		"backslash":         `bad\service`,
		"colon":             "bad:service",
		"space":             "bad service",
		"null":              string([]byte{'b', 0, 'd'}),
	}
	for name, service := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Empty(t, daemon.DefaultSocketPath(service))
		})
	}
}

func TestHTTPClientRefusesRedirects(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/secret", http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	ep := daemon.Endpoint{Network: daemon.NetworkTCP, Address: redirector.Listener.Addr().String()}
	resp, err := doRequest(t, ep.HTTPClient(daemon.HTTPClientOptions{}), http.MethodGet, ep.BaseURL()+"/api/ping", "", nil)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Zero(t, targetHits.Load(), "daemon HTTPClient must not follow redirects")
}
