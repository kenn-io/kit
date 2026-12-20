//go:build screenshots

package clock_test

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/clock"
)

func TestScreenshotsEnabledWithTheTag(t *testing.T) {
	assert.True(t, clock.ScreenshotsEnabled)
}

func TestFromScreenshotsEnvUsesSystemWhenUnsetOrBlank(t *testing.T) {
	t.Run("unset", func(t *testing.T) {
		t.Setenv(testEnvVar, "") // Restores the original value after the test.
		require.NoError(t, os.Unsetenv(testEnvVar))
		c, err := clock.FromScreenshotsEnv(testEnvVar)
		require.NoError(t, err)
		requireSystemNow(t, c)
	})
	t.Run("blank", func(t *testing.T) {
		t.Setenv(testEnvVar, " \t\n")
		c, err := clock.FromScreenshotsEnv(testEnvVar)
		require.NoError(t, err)
		requireSystemNow(t, c)
	})
}

func TestFromScreenshotsEnvFixesTheTimeFromTheEnvironment(t *testing.T) {
	t.Setenv(testEnvVar, "  2001-02-03T04:05:06.5+01:00\n")
	c, err := clock.FromScreenshotsEnv(testEnvVar)
	require.NoError(t, err)
	assert.Equal(t, time.Date(2001, 2, 3, 3, 5, 6, 500000000, time.UTC), c.Now())
}

func TestFromScreenshotsEnvRejectsMalformedTimes(t *testing.T) {
	t.Setenv(testEnvVar, "2001-02-03")
	c, err := clock.FromScreenshotsEnv(testEnvVar)
	require.ErrorContains(t, err, `clock: `+testEnvVar+`: fixed time "2001-02-03" is not an RFC 3339 timestamp`)
	assert.Nil(t, c)
}
