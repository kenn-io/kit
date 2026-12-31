package localrequest

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestForwardingHeaders(t *testing.T) {
	for _, name := range []string{
		"via", "Forwarded", "X-Real-IP", "CF-Connecting-IP", "CF-Connecting-IPv6", "True-Client-IP",
		"x-forwarded-port", "Tailscale-User-Login",
	} {
		assert.True(t, HasForwardingHeader(http.Header{name: {""}}), name)
	}
	assert.False(t, HasForwardingHeader(http.Header{
		"X-Forwarded":        {"unrelated"},
		"Tailscale-Userland": {"unrelated"},
	}))
}

func TestIsDirect(t *testing.T) {
	for _, tc := range []struct {
		remote string
		want   bool
	}{
		{"127.0.0.1:1234", true},
		{"127.0.0.2:1234", true},
		{"[::1]:1234", true},
		{"[::ffff:127.0.0.1]:1234", true},
		{"192.168.1.2:1234", false},
		{"[2001:db8::1]:1234", false},
		{"localhost:1234", false},
		{"127.0.0.1:bad", false},
		{"127.0.0.1", false},
		{"[::1%eth0]:1234", false},
		{"", false},
	} {
		t.Run(tc.remote, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/", nil)
			r.RemoteAddr = tc.remote
			assert.Equal(t, tc.want, IsDirect(r))
		})
	}

	t.Run("forwarded loopback", func(t *testing.T) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Forwarded", "")
		assert.False(t, IsDirect(r))
	})

	t.Run("Unix socket", func(t *testing.T) {
		ctx := context.WithValue(t.Context(), http.LocalAddrContextKey, &net.UnixAddr{Net: "unix", Name: "/server.sock"})
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
		r.RemoteAddr = "@"
		assert.True(t, IsDirect(r))

		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		assert.False(t, IsDirect(r))
	})
}
