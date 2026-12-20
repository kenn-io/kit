package embedlocal

import "time"

// BatchItems and RequestTimeout are transport defaults for an endpoint this
// package discovers, used when the user has not set their own values.
// BatchItems applies to Ollama, GPU kennembed, and other servers. When
// kennembed runs text on the CPU, it sends Kit-Batch-Items: 1 on text
// responses and Kit's client lowers its batch size to 1 after the first
// successful reply. A caller that builds its own requests should follow
// Kit-Batch-Items. Send one request at a time to a CPU kennembed.
const (
	BatchItems     = 8
	RequestTimeout = 5 * time.Minute
)
