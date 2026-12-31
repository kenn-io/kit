// Package httptransporttest simulates silent HTTP/2 connections in tests.
package httptransporttest

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"sync/atomic"
)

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

// InterceptFirst wraps a test server's TLS dialer. Calling silence drops
// writes on its first connection without a FIN or reset.
func InterceptFirst(tr *http.Transport) (count func() int32, silence func()) {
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

	return dials.Load, func() { drop.Store(true) }
}
