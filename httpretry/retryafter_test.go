package httpretry_test

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kit/httpretry"
)

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		value       string
		limit, want time.Duration
		ok          bool
	}{
		{"0", 0, 0, true},
		{" \t003 ", 0, 3 * time.Second, true},
		{"2", 1500 * time.Millisecond, 1500 * time.Millisecond, true},
		{"9223372036", 0, 9223372036 * time.Second, true},
		{"9223372037", 0, math.MaxInt64, true},
		{"18446744073709551616", time.Minute, time.Minute, true},
		{"Sat, 01 Jan 2000 00:00:03 GMT", 0, 3 * time.Second, true},
		{"Saturday, 01-Jan-00 00:00:03 GMT", time.Second, time.Second, true},
		{"Sat Jan  1 00:00:03 2000", 0, 3 * time.Second, true},
		{"Fri, 31 Dec 1999 23:59:59 GMT", 0, 0, true},
		{"", 0, 0, false},
		{" +3", 0, 0, false},
		{"-1", 0, 0, false},
		{"1.5", 0, 0, false},
		{"1 2", 0, 0, false},
		{"18446744073709551616x", time.Minute, 0, false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			delay, ok := httpretry.ParseRetryAfter(tc.value, now, tc.limit)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, delay)
		})
	}
}
