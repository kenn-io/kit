// Package httpretry parses HTTP retry hints without deciding which
// requests are safe to retry.
package httpretry

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ParseRetryAfter returns the delay requested by a Retry-After header,
// relative to now. A positive limit caps both delay-seconds and HTTP dates.
// Without a limit, unrepresentable delays saturate at the largest duration.
// Zero seconds and past dates return (0, true); malformed values return
// (0, false). The caller decides whether to fall back to its own backoff.
func ParseRetryAfter(value string, now time.Time, limit time.Duration) (time.Duration, bool) {
	value = strings.Trim(value, " \t")
	if value == "" {
		return 0, false
	}
	if limit <= 0 {
		limit = math.MaxInt64
	}
	// Check the entire field before saturating: ParseUint can report a
	// range error before it reaches a malformed suffix.
	if strings.Trim(value, "0123456789") == "" {
		seconds, err := strconv.ParseUint(value, 10, 64)
		if err != nil || seconds > uint64(limit/time.Second) {
			return limit, true
		}
		return time.Duration(seconds) * time.Second, true
	}
	when, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	return min(max(when.Sub(now), 0), limit), true
}
