package embedclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/httptransport"
)

// ErrOrigin reports that a request left the configured endpoint origin.
var ErrOrigin = errors.New("embed request origin does not match the configured endpoint")

type originTransport struct {
	base   http.RoundTripper
	origin string
	apiKey string
}

func (t *originTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	origin, err := embedconfig.Origin(req.URL)
	if err != nil || origin != t.origin {
		return nil, ErrOrigin
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	if t.apiKey == "" || req.Header.Get("Authorization") != "" {
		return base.RoundTrip(req)
	}
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+t.apiKey)
	return base.RoundTrip(clone)
}

// Share a connection pool even when callers build a client per request.
var defaultPools sync.Map // *http.Transport -> *http.Transport

func defaultPool(base *http.Transport) *http.Transport {
	if pool, ok := defaultPools.Load(base); ok {
		return pool.(*http.Transport)
	}
	tr := base.Clone()
	httptransport.ConfigureHTTP2HealthCheck(tr)
	pool, _ := defaultPools.LoadOrStore(base, tr)
	return pool.(*http.Transport)
}

func pinClient(caller *http.Client, origin, apiKey string, timeout time.Duration) *http.Client {
	if caller == nil {
		caller = &http.Client{Timeout: timeout}
		if base, ok := http.DefaultTransport.(*http.Transport); ok {
			caller.Transport = defaultPool(base)
		}
	}
	clone := *caller
	clone.Transport = &originTransport{base: caller.Transport, origin: origin, apiKey: apiKey}
	return &clone
}

// postJSON owns the common bounded HTTP exchange for text and face requests.
func (c *Client) postJSON(ctx context.Context, endpoint string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("embed request failed")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, classifyTransport(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := newAPIError(resp, c.api)
		// A loopback URL alone could point to Ollama or a local proxy.
		if resp.StatusCode == http.StatusTooManyRequests && resp.Header.Get("Server") == "kennembed" {
			host := req.URL.Hostname()
			if strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback() {
				if api, ok := errors.AsType[*APIError](err); ok && api.Reason == ReasonRateLimited && api.RetryAfter > 0 {
					return nil, &kennembedBusyError{api}
				}
			}
		}
		return nil, err
	}
	if endpoint == c.endpoint {
		c.learnBatchHint(resp.Header)
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, c.maxResponse+1))
	if err != nil {
		return nil, &TransportError{Err: err}
	}
	if int64(len(payload)) > c.maxResponse {
		return nil, ErrResponseTooLarge
	}
	return payload, nil
}
