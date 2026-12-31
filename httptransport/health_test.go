package httptransport

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigureHTTP2HealthCheckPreservesSettings(t *testing.T) {
	for _, tc := range []struct {
		send, ping         time.Duration
		wantSend, wantPing time.Duration
	}{
		{time.Minute, 0, time.Minute, 5 * time.Second},
		{0, time.Minute, 15 * time.Second, time.Minute},
	} {
		cfg := &http.HTTP2Config{SendPingTimeout: tc.send, PingTimeout: tc.ping, MaxReadFrameSize: 32768}
		tr := &http.Transport{HTTP2: cfg}
		ConfigureHTTP2HealthCheck(tr)
		assert.Equal(t, tc.wantSend, tr.HTTP2.SendPingTimeout)
		assert.Equal(t, tc.wantPing, tr.HTTP2.PingTimeout)
		assert.Equal(t, 32768, tr.HTTP2.MaxReadFrameSize)
		assert.Equal(t, tc.send, cfg.SendPingTimeout)
		assert.Equal(t, tc.ping, cfg.PingTimeout)
	}
}

type silentConn struct {
	*tls.Conn
	drop *atomic.Bool
}

func (c *silentConn) Write(p []byte) (int, error) {
	if c.drop.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func TestHTTP2HealthCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/slow" {
				time.Sleep(time.Minute)
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		server.EnableHTTP2 = true
		client := server.Client()
		client.Timeout = 2 * time.Minute
		tr := client.Transport.(*http.Transport)
		ConfigureHTTP2HealthCheck(tr)

		var dials atomic.Int32
		var drop atomic.Bool
		dial := tr.DialTLSContext
		tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dial(ctx, network, addr)
			if err != nil || dials.Add(1) != 1 {
				return conn, err
			}
			tc := conn.(*tls.Conn)
			if err := tc.HandshakeContext(ctx); err != nil {
				tc.Close()
				return nil, err
			}
			return &silentConn{Conn: tc, drop: &drop}, nil
		}

		get := func(path string) {
			t.Helper()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com"+path, nil)
			require.NoError(t, err)
			resp, err := client.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, 2, resp.ProtoMajor)
			require.Equal(t, http.StatusNoContent, resp.StatusCode)
		}
		get("/slow")
		require.Equal(t, int32(1), dials.Load())

		// Lose the first connection without a FIN or reset.
		drop.Store(true)
		time.Sleep(30 * time.Second)
		get("/next")
		assert.Equal(t, int32(2), dials.Load())
	})
}
