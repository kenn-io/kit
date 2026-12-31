// Package httptransport configures HTTP client transports.
package httptransport

import (
	"net/http"
	"time"
)

// ConfigureHTTP2HealthCheck makes transport probe HTTP/2 connections after
// 15 seconds without a frame and close them if no reply arrives within
// 5 seconds. It preserves each nonzero timeout and doesn't enable HTTP/2
// on transports that don't use it. Call it before the transport's first use.
func ConfigureHTTP2HealthCheck(transport *http.Transport) {
	if transport == nil {
		return
	}
	var cfg http.HTTP2Config
	if transport.HTTP2 != nil {
		cfg = *transport.HTTP2
	}
	if cfg.SendPingTimeout == 0 {
		cfg.SendPingTimeout = 15 * time.Second
	}
	if cfg.PingTimeout == 0 {
		cfg.PingTimeout = 5 * time.Second
	}
	transport.HTTP2 = &cfg
}
