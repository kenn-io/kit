//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package endpointpolicy_test

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"

	"go.kenn.io/kit/endpointpolicy"
)

// cases is five times Hegel's default. Hegel reuses parts of earlier cases, so
// 100 of them miss rare combinations that 100 independent ones would reach.
const cases = 500

// Prefixes the address generator draws from, so policy boundaries are hit
// far more often than uniform random addresses would hit them.
var interestingPrefixes = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.0.0.0/8"),
	netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("fc00::/6"),
	netip.MustParsePrefix("169.0.0.0/8"), netip.MustParsePrefix("fe80::/9"),
	netip.MustParsePrefix("100.0.0.0/8"), netip.MustParsePrefix("0.0.0.0/24"),
	netip.MustParsePrefix("::/120"), netip.MustParsePrefix("::ffff:0.0.0.0/96"),
	netip.MustParsePrefix("8.8.0.0/16"), netip.MustParsePrefix("2001:4860::/32"),
	netip.MustParsePrefix("224.0.0.0/4"), netip.MustParsePrefix("ff00::/8"),
	netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0"),
}

// addrGen draws an address inside one of prefixes, with random host bits.
func addrGen(prefixes []netip.Prefix) hegel.Generator[netip.Addr] {
	return hegel.Composite(func(tc hegel.TestCase) netip.Addr {
		p := hegel.Draw(tc, hegel.SampledFrom(prefixes))
		b := p.Addr().AsSlice()
		for i := range b {
			fixed := min(max(p.Bits()-8*i, 0), 8)
			mask := byte(0xff << (8 - fixed))
			b[i] = b[i]&mask | hegel.Draw(tc, hegel.Integers[byte](0, 255))&^mask
		}
		addr, _ := netip.AddrFromSlice(b)
		return addr
	})
}

func filterPrefixes(v4 bool) []netip.Prefix {
	var out []netip.Prefix
	for _, p := range interestingPrefixes {
		if p.Addr().Is4() == v4 {
			out = append(out, p)
		}
	}
	return out
}

// text draws strings in which half the characters are ones that parsers treat
// specially, such as whitespace, quotes and escapes. hegel.Text rarely puts
// them where they matter, such as at either end.
var text = hegel.Map(
	hegel.Lists(hegel.OneOf(
		hegel.SampledFrom(strings.Split("Aa?~!@#$%^&*_-+=.,:; \t\r\n/\\|([{<'\"`\x00\v\x1b\x7f\ufeff\ufffd\u202eȺ", "")),
		hegel.Characters(),
	)),
	func(chars []string) string { return strings.Join(chars, "") },
)

// urlish draws either arbitrary text or a URL assembled from plausible parts.
var urlish = hegel.OneOf(
	text,
	hegel.Composite(func(tc hegel.TestCase) string {
		scheme := hegel.Draw(tc, hegel.SampledFrom([]string{"http", "https", "HTTP", "ftp", ""}))
		host := hegel.Draw(tc, hegel.SampledFrom([]string{
			"localhost", "127.0.0.1", "10.0.0.1", "8.8.8.8", "[::1]", "[fe80::1%eth0]",
			"service", "user@example.test", ":443", "",
		}))
		port := hegel.Draw(tc, hegel.SampledFrom([]string{"", ":80", ":443", ":8080"}))
		path := hegel.Draw(tc, hegel.SampledFrom([]string{"", "/", "/v1", "/../", "/%2e%2e", "/a%2Fb/"}))
		tail := hegel.Draw(tc, hegel.SampledFrom([]string{"", "?", "#", "?q=1", "#f"}))
		return scheme + "://" + host + port + path + tail
	}),
)

func TestIPAddressPolicyProperty(t *testing.T) {
	// CIDR membership is an independent oracle for the documented address sets.
	loopback := []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}
	private := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("fc00::/7"),
		netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("0.0.0.0/32"),
		netip.MustParsePrefix("::/128"),
	}
	hegel.Test(t, func(ht *hegel.T) {
		ip := hegel.Draw(ht, addrGen(interestingPrefixes))
		trust := hegel.Draw(ht, hegel.Booleans())
		scheme := hegel.Draw(ht, hegel.SampledFrom([]string{"http", "https"}))
		raw := scheme + "://" + net.JoinHostPort(ip.String(), "8080") + "/v1"
		wantAllowed := scheme == "https"
		for _, prefix := range loopback {
			wantAllowed = wantAllowed || prefix.Contains(ip.Unmap())
		}
		for _, prefix := range private {
			wantAllowed = wantAllowed || trust && prefix.Contains(ip.Unmap())
		}
		got, err := endpointpolicy.CanonicalEndpoint(raw, trust, "catalog")
		if !wantAllowed {
			require.EqualError(ht, err, "catalog plaintext http requires loopback or an explicitly trusted private address")
			assert.Empty(ht, got)
			return
		}
		require.NoError(ht, err)
		assert.Equal(ht, raw, got)
	}, hegel.WithTestCases(cases))
}

func TestCanonicalizationAndIdempotenceProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		segment := hegel.Draw(ht, text)
		trust := hegel.Draw(ht, hegel.Booleans())
		raw := " HTTPS://Example.TEST:443/" + url.PathEscape(segment) + "/// "
		got, err := endpointpolicy.CanonicalEndpoint(raw, trust, "catalog")
		if strings.Contains("/"+segment+"/", "/../") {
			require.EqualError(ht, err, "catalog endpoint path must not contain a parent segment")
			return
		}
		require.NoError(ht, err)
		assert.Equal(ht, "https://example.test"+strings.TrimRight("/"+url.PathEscape(segment), "/"), got)
		again, err := endpointpolicy.CanonicalEndpoint(got, trust, "catalog")
		require.NoError(ht, err)
		assert.Equal(ht, got, again)
	}, hegel.WithTestCases(cases))
}

func TestTrustMonotonicityProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		raw := hegel.Draw(ht, urlish)
		without, strictErr := endpointpolicy.CanonicalEndpoint(raw, false, "catalog")
		with, trustedErr := endpointpolicy.CanonicalEndpoint(raw, true, "catalog")
		if strictErr == nil {
			require.NoError(ht, trustedErr)
			assert.Equal(ht, without, with)
		}
	}, hegel.WithTestCases(cases))
}

func TestMappedIPv4PolicyProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		ip := hegel.Draw(ht, addrGen(filterPrefixes(true)))
		trust := hegel.Draw(ht, hegel.Booleans())
		_, plainErr := endpointpolicy.CanonicalEndpoint("http://"+ip.String(), trust, "")
		octets := ip.As4()
		for _, host := range []string{"::ffff:" + ip.String(), fmt.Sprintf("::ffff:%x:%x", octets[0:2], octets[2:4])} {
			_, mappedErr := endpointpolicy.CanonicalEndpoint("http://["+host+"]", trust, "")
			assert.Equal(ht, plainErr == nil, mappedErr == nil, host)
		}
	}, hegel.WithTestCases(cases))
}

func TestZonesPreservePolicyAndTextProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		ip := hegel.Draw(ht, addrGen(filterPrefixes(false)))
		zone := hegel.Draw(ht, hegel.FromRegex(`[A-Za-z][A-Za-z0-9_.%]*`, true))
		trust := hegel.Draw(ht, hegel.Booleans())
		scheme := hegel.Draw(ht, hegel.SampledFrom([]string{"http", "https"}))
		base := scheme + "://[" + ip.String() + "]"
		want, baseErr := endpointpolicy.CanonicalEndpoint(base, trust, "catalog")
		encodedZone := strings.ReplaceAll(zone, "%", "%25")
		zoned := scheme + "://[" + ip.String() + "%25" + encodedZone + "]"
		got, err := endpointpolicy.CanonicalEndpoint(zoned, trust, "catalog")
		if baseErr != nil {
			require.EqualError(ht, err, baseErr.Error())
			return
		}
		require.NoError(ht, err)
		assert.Equal(ht, strings.TrimSuffix(want, "]")+"%25"+encodedZone+"]", got)
		if !strings.Contains(zone, "%") {
			bare, bareErr := endpointpolicy.CanonicalEndpoint(scheme+"://["+ip.String()+"%"+zone+"]", trust, "catalog")
			require.NoError(ht, bareErr)
			assert.Equal(ht, got, bare)
		}
		again, err := endpointpolicy.CanonicalEndpoint(got, trust, "catalog")
		require.NoError(ht, err)
		assert.Equal(ht, got, again)
		u := &url.URL{Scheme: scheme, Host: "[" + strings.ToUpper(ip.String()) + "%" + zone + "]"}
		origin, err := endpointpolicy.Origin(u, "catalog")
		require.NoError(ht, err)
		assert.Equal(ht, got, origin)
	}, hegel.WithTestCases(cases))
}

func TestPortsAndWhitespaceProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		port := hegel.Draw(ht, hegel.Integers(1, 65535))
		scheme := hegel.Draw(ht, hegel.SampledFrom([]string{"http", "https"}))
		host := hegel.Draw(ht, hegel.SampledFrom([]string{"LOCALHOST", "[::1]", "[FE80::A%25En0]", "SERVICE.example"}))
		space := strings.Join(hegel.Draw(ht, hegel.Lists(hegel.SampledFrom([]string{" ", "\t", "\n", "\u00a0", "\u2003"}))), "")
		authority := host
		defaultPort := scheme == "http" && port == 80 || scheme == "https" && port == 443
		if !defaultPort {
			authority += fmt.Sprintf(":%d", port)
		}
		want := scheme + "://" + strings.ReplaceAll(strings.ToLower(authority), "en0", "En0") + "/V1%2fItem"
		raw := space + strings.ToUpper(scheme) + "://" + host + fmt.Sprintf(":%d/V1%%2fItem///", port) + space
		got, err := endpointpolicy.CanonicalEndpoint(raw, true, "catalog")
		require.NoError(ht, err)
		assert.Equal(ht, want, got)
	}, hegel.WithTestCases(cases))
}

func TestDecodedParentSegmentsProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		dot := hegel.SampledFrom([]string{".", "%2e", "%2E"})
		sep := hegel.SampledFrom([]string{"/", "%2f", "%2F"})
		path := "/safe" + hegel.Draw(ht, sep) + hegel.Draw(ht, dot) + hegel.Draw(ht, dot) + hegel.Draw(ht, sep) + "child"
		trust := hegel.Draw(ht, hegel.Booleans())
		_, err := endpointpolicy.CanonicalEndpoint("https://example.test"+path, trust, "catalog")
		require.EqualError(ht, err, "catalog endpoint path must not contain a parent segment")
	}, hegel.WithTestCases(cases))
}

func TestStructuralFaultsAndPrecedenceProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		path := url.PathEscape(hegel.Draw(ht, text))
		fault := hegel.Draw(ht, hegel.SampledFrom([]struct{ raw, message string }{
			{"ftp://user@example.test/../?q=1", "endpoint must use http or https"},
			{"https://:443/" + path, "endpoint must include a host"},
			{"https://@example.test/" + path + "?q=1", "endpoint must not include userinfo"},
			{"http://example.test/../?q=" + path, "endpoint must not include a query or fragment"},
			{"http://example.test/#value", "endpoint must not include a query or fragment"},
			{"http://example.test/../", "endpoint path must not contain a parent segment"},
		}))
		trust := hegel.Draw(ht, hegel.Booleans())
		got, err := endpointpolicy.CanonicalEndpoint(fault.raw, trust, "")
		require.EqualError(ht, err, fault.message)
		assert.Empty(ht, got)
	}, hegel.WithTestCases(cases))
}

func TestSubjectDiagnosticsProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		raw := hegel.Draw(ht, urlish)
		subject := hegel.Draw(ht, hegel.OneOf(text, hegel.Map(hegel.Binary(0, -1), func(b []byte) string { return string(b) })))
		prefix := subject
		if prefix != "" {
			prefix += " "
		}
		trust := hegel.Draw(ht, hegel.Booleans())
		want, wantErr := endpointpolicy.CanonicalEndpoint(raw, trust, "")
		got, err := endpointpolicy.CanonicalEndpoint(raw, trust, subject)
		assert.Equal(ht, want, got)
		if wantErr == nil {
			require.NoError(ht, err)
		} else {
			require.EqualError(ht, err, prefix+wantErr.Error())
		}
		u := &url.URL{Scheme: hegel.Draw(ht, text), Host: raw}
		want, wantErr = endpointpolicy.Origin(u, "")
		got, err = endpointpolicy.Origin(u, subject)
		assert.Equal(ht, want, got)
		if wantErr == nil {
			require.NoError(ht, err)
		} else {
			require.EqualError(ht, err, prefix+wantErr.Error())
		}
	}, hegel.WithTestCases(cases))
}

func TestOriginProjectionProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		scheme := hegel.Draw(ht, hegel.SampledFrom([]string{"https", "HTTPS", "http", "HtTp", "ftp"}))
		host := hegel.Draw(ht, hegel.SampledFrom([]string{"EXAMPLE.TEST", "127.0.0.1", "[FE80::1%En0]"}))
		port := hegel.Draw(ht, hegel.SampledFrom([]string{"80", "443", "8080"}))
		u := &url.URL{
			Scheme: scheme, Host: host + ":" + port,
			Path: hegel.Draw(ht, text), RawPath: hegel.Draw(ht, text),
			RawQuery: hegel.Draw(ht, text), Fragment: hegel.Draw(ht, text),
			Opaque: hegel.Draw(ht, text), ForceQuery: hegel.Draw(ht, hegel.Booleans()),
			User: url.UserPassword(hegel.Draw(ht, text), hegel.Draw(ht, text)),
		}
		wantHost := strings.ReplaceAll(strings.ReplaceAll(strings.ToLower(host), "%", "%25"), "en0", "En0")
		defaultPort := scheme == "https" && port == "443" || scheme == "http" && port == "80"
		if !defaultPort {
			wantHost += ":" + port
		}
		want := strings.ToLower(scheme) + "://" + wantHost
		got, err := endpointpolicy.Origin(u, "catalog")
		require.NoError(ht, err)
		assert.Equal(ht, want, got)
	}, hegel.WithTestCases(cases))
}
