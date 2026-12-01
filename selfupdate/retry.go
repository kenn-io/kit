package selfupdate

import (
	"errors"
	"net/http"

	"go.kenn.io/kit/internal/httpretry"
)

type checksumTransport struct {
	base   http.RoundTripper
	custom bool
}

func (t checksumTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil && (t.custom || req.URL.Scheme == "http" || req.URL.Scheme == "https") {
		return resp, httpretry.Temporary{Err: err}
	}
	return resp, err
}

func (c Client) retryClient() Client {
	client := *c.httpClient()
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	defaultTransport, isHTTPTransport := transport.(*http.Transport)
	client.Transport = checksumTransport{base: transport, custom: client.Transport != nil && (!isHTTPTransport || defaultTransport != http.DefaultTransport)}
	c.HTTPClient = &client
	return c
}

func isTemporary(err error) bool { var e httpretry.Temporary; return errors.As(err, &e) }
