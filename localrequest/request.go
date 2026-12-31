// Package localrequest lets HTTP servers share a direct local request check
// while keeping their own authentication and trusted proxy policies.
package localrequest

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// HasForwardingHeader reports whether a header marks the request as forwarded.
// Even an empty header counts. Its value can't establish that a proxy is trusted.
func HasForwardingHeader(header http.Header) bool {
	for name := range header {
		key := http.CanonicalHeaderKey(name)
		switch key {
		case "Via", "Forwarded", "X-Real-Ip", "Cf-Connecting-Ip", "Cf-Connecting-Ipv6", "True-Client-Ip":
			return true
		}
		if strings.HasPrefix(key, "X-Forwarded-") || strings.HasPrefix(key, "Tailscale-User-") {
			return true
		}
	}
	return false
}

// IsDirect reports whether r arrived over a Unix socket or from a loopback
// IP and port, without forwarding headers. A local proxy that adds no such
// headers is indistinguishable from a direct client.
func IsDirect(r *http.Request) bool {
	if HasForwardingHeader(r.Header) {
		return false
	}
	if socket, ok := r.Context().Value(http.LocalAddrContextKey).(*net.UnixAddr); ok {
		return socket != nil
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	return err == nil && peer.Addr().Zone() == "" && peer.Addr().IsLoopback()
}
