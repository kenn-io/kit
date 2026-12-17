//go:build !screenshots

package clock_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/clock"
)

func TestScreenshotsDisabledByDefault(t *testing.T) {
	assert.False(t, clock.ScreenshotsEnabled)
}

func TestFromScreenshotsEnvIgnoresTheEnvironmentWithoutTheTag(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
	}{
		{name: "valid time", value: "2001-02-03T04:05:06Z"},
		{name: "malformed time", value: "not a time"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(testEnvVar, tc.value)
			c, err := clock.FromScreenshotsEnv(testEnvVar)
			require.NoError(t, err)
			requireSystemNow(t, c)
		})
	}
}
