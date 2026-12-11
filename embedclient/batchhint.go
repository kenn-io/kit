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
// server's hint.
func (c *Client) requestItems() int {
	if h := int(c.hint.Load()); h > 0 && !c.ignoreHint {
		return min(c.batchItems, h)
	}
	return c.batchItems
}

// learnBatchHint reads the server's batch request from a successful response.
func (c *Client) learnBatchHint(h http.Header) {
	if n, err := strconv.Atoi(h.Get(BatchItemsHeader)); err == nil && n > 0 {
		c.hint.Store(int32(min(n, math.MaxInt32)))
	}
}
