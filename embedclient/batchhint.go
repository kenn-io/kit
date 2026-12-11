package embedclient

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kit/daemon"
)

// BatchItemsHeader is the response header kennembed sets to the inputs per
// request it wants. Clients lower their batch to it.
const BatchItemsHeader = "Kit-Batch-Items"

// builtinService is the ping service name of kennembed. It repeats
// embedlocal.Service, which this package can't import, because embedlocal's
// internal tests import embedclient.
const builtinService = "kit-embed"

const identifyTimeout = 2 * time.Second

func loopbackHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// requestItems is the inputs per request: the configured cap, lowered to the
// server's hint.
func (c *Client) requestItems() int {
	if h := int(c.hint.Load()); h > 0 {
		return min(c.batchItems, h)
	}
	return c.batchItems
}

// identifyBudget is the time the identity ping may take: identifyTimeout, or
// a quarter of the caller's remaining deadline when that is shorter. It is
// never zero, because ProbeOptions reads zero as its own default.
func identifyBudget(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return identifyTimeout
	}
	return max(min(identifyTimeout, time.Until(deadline)/4), time.Nanosecond)
}

// identify asks a loopback endpoint who it is before the first request.
// kennembed answers "kit-embed" and gets one input per request. Any other
// reply, such as Ollama's 404, keeps the configured batch. Transport failures
// and retryable statuses (5xx, 408, 429) give no verdict, so the next call
// asks again.
func (c *Client) identify(ctx context.Context) {
	if !c.probe || c.identified.Load() {
		return
	}
	_, err := daemon.ProbeHTTP(ctx, c.http, c.origin, daemon.ProbeOptions{ExpectedService: builtinService, Timeout: identifyBudget(ctx)})
	if err == nil {
		c.hint.CompareAndSwap(0, 1)
		c.identified.Store(true)
		return
	}
	// ProbeHTTP returns the transport error as is and every HTTP reply
	// problem (status, body, service name) as a plain error.
	if _, transport := errors.AsType[*url.Error](err); transport || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		return
	}
	// A proxy's 502/503/504, a timeout, or a rate limit says nothing about
	// the endpoint, so the next call asks again.
	if se, ok := errors.AsType[*daemon.StatusError](err); ok &&
		(se.Code >= 500 || se.Code == http.StatusRequestTimeout || se.Code == http.StatusTooManyRequests) {
		return
	}
	c.identified.Store(true)
}

// learnBatchHint reads the server's batch request from a successful response.
// kennembed sends the header on every success, so a success without it ends
// identification too.
func (c *Client) learnBatchHint(h http.Header) {
	c.identified.Store(true)
	if n, err := strconv.Atoi(h.Get(BatchItemsHeader)); err == nil && n > 0 {
		c.hint.Store(int32(n))
	}
}
