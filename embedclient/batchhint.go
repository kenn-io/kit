package embedclient

import (
	"math"
	"net/http"
	"strconv"
)

// BatchItemsHeader is the response header a server may set to the inputs per
// request it wants. Clients lower their batch to it.
const BatchItemsHeader = "Kit-Batch-Items"

// requestItems is the inputs per request: the configured cap, lowered to the
// server's hint and to the size whose response fits the byte limit.
func (c *Client) requestItems() int {
	items := c.batchItems
	if fit := int(c.fit.Load()); fit > 0 {
		items = min(items, fit)
	}
	if h := int(c.hint.Load()); h > 0 && !c.ignoreHint {
		items = min(items, h)
	}
	return items
}

// lowerFit remembers that a larger request exceeded the response limit, so
// later requests do not pay for vectors they have to discard.
func (c *Client) lowerFit(items int) {
	if items > 0 && items < c.requestItems() {
		c.fit.Store(int32(min(items, math.MaxInt32)))
	}
}

// learnBatchHint reads the server's batch request from a successful response.
func (c *Client) learnBatchHint(h http.Header) {
	if n, err := strconv.Atoi(h.Get(BatchItemsHeader)); err == nil && n > 0 {
		c.hint.Store(int32(min(n, math.MaxInt32)))
	}
}
