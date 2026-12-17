package clock_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/clock"
)

const testEnvVar = "KIT_CLOCK_TEST_FIXED_TIME"

// requireSystemNow checks that c reads the running system time.
func requireSystemNow(t *testing.T, c clock.Clock) {
	t.Helper()
	before := time.Now()
	got := c.Now()
	after := time.Now()
	require.False(t, got.Before(before), "Now() = %v, before %v", got, before)
	require.False(t, got.After(after), "Now() = %v, after %v", got, after)
}

func TestSystemReadsTheSystemTime(t *testing.T) {
	requireSystemNow(t, clock.System())
}

func TestFixedReturnsTheSameInstantInUTC(t *testing.T) {
	plusFive := time.FixedZone("UTC+5", 5*60*60)
	c := clock.Fixed(time.Date(2026, 3, 4, 10, 6, 7, 8, plusFive))

	want := time.Date(2026, 3, 4, 5, 6, 7, 8, time.UTC)
	for range 2 {
		got := c.Now()
		assert.Equal(t, want, got)
		assert.Equal(t, time.UTC, got.Location())
	}
}

func TestFuncCallsTheGivenFunction(t *testing.T) {
	calls := 0
	c := clock.Func(func() time.Time {
		calls++
		return time.Unix(int64(calls), 0)
	})

	assert.Equal(t, time.Unix(1, 0), c.Now())
	assert.Equal(t, time.Unix(2, 0), c.Now())
}

func TestFuncWithNilFallsBackToSystem(t *testing.T) {
	requireSystemNow(t, clock.Func(nil))
}

func TestParseFixed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		want    time.Time
		wantErr string
	}{
		{name: "RFC 3339 UTC", raw: "2026-03-04T05:06:07Z", want: time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)},
		{name: "offset converted to UTC", raw: "2026-03-04T05:06:07-07:00", want: time.Date(2026, 3, 4, 12, 6, 7, 0, time.UTC)},
		{name: "nanoseconds", raw: "2026-03-04T05:06:07.123456789+02:00", want: time.Date(2026, 3, 4, 3, 6, 7, 123456789, time.UTC)},
		{name: "empty", raw: "", wantErr: "clock: fixed time is empty"},
		{name: "date only", raw: "2026-03-04", wantErr: `clock: fixed time "2026-03-04" is not an RFC 3339 timestamp`},
		{name: "space separator", raw: "2026-03-04 05:06:07Z", wantErr: "is not an RFC 3339 timestamp"},
		{name: "no zone", raw: "2026-03-04T05:06:07", wantErr: "is not an RFC 3339 timestamp"},
		{name: "surrounding space", raw: " 2026-03-04T05:06:07Z", wantErr: "is not an RFC 3339 timestamp"},
		{name: "out of range", raw: "2026-02-30T05:06:07Z", wantErr: "is not an RFC 3339 timestamp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := clock.ParseFixed(tc.raw)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Nil(t, c)
				return
			}
			require.NoError(t, err)
			got := c.Now()
			assert.Equal(t, tc.want, got)
			assert.Equal(t, time.UTC, got.Location())
		})
	}
}
