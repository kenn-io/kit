package embedlocal

import "time"

// BatchItems and RequestTimeout are transport defaults for an endpoint this
// package discovers, used when the user has not set their own values.
// BatchItems applies to Ollama and other servers. For kennembed, Kit's client
// identifies the server and sends one input per request. A caller that builds
// its own requests to kennembed sends one input per request and follows
// Kit-Batch-Items. Send one request at a time to kennembed.
const (
	BatchItems     = 8
	RequestTimeout = 5 * time.Minute
)
