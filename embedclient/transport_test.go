package embedclient_test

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

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
)

type silentConn struct {
	*tls.Conn
	drop atomic.Bool
}

func (c *silentConn) Write(p []byte) (int, error) {
	if c.drop.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func TestEmbedReplacesSilentHTTP2Connection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, 2, r.ProtoMajor)
			writeJSON(t, w, map[string]any{
				"data": []map[string]any{{"index": 0, "embedding": []float64{1, 0}}},
			})
		}))
		server.EnableHTTP2 = true
		tr := server.Client().Transport.(*http.Transport)
		cfg := &http.HTTP2Config{}
		tr.HTTP2 = cfg
		dial := tr.DialTLSContext
		var first silentConn
		var dials atomic.Int32
		tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dial(ctx, network, addr)
			if err != nil || dials.Add(1) != 1 {
				return conn, err
			}
			first.Conn = conn.(*tls.Conn)
			if err := first.HandshakeContext(ctx); err != nil {
				first.Close()
				return nil, err
			}
			return &first, nil
		}

		old := http.DefaultTransport
		http.DefaultTransport = tr
		defer func() { http.DefaultTransport = old }()
		client, err := embedclient.New(embedclient.Options{
			Model:      unitModel(),
			Deployment: embedconfig.Deployment{BaseURL: "https://example.com"},
		})
		require.NoError(t, err)
		_, err = client.Embed(t.Context(), oneText())
		require.NoError(t, err)
		require.Equal(t, int32(1), dials.Load())

		first.drop.Store(true)
		time.Sleep(30 * time.Second)
		_, err = client.Embed(t.Context(), oneText())
		require.NoError(t, err)
		assert.Equal(t, int32(2), dials.Load())
		assert.Same(t, cfg, tr.HTTP2)
		assert.Zero(t, cfg.SendPingTimeout)
		assert.Zero(t, cfg.PingTimeout)
	})
}
