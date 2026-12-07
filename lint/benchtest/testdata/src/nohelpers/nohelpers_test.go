package nohelpers

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocalPollingFactoryWithoutNamedHelpers(t *testing.T) {
	start := time.Now()
	makeCond := func() func() bool {
		assert.Less(t, time.Since(start), time.Second) // want "assert.Less compares wall-clock duration"
		return func() bool {
			return time.Since(start) > time.Millisecond
		}
	}
	cond := makeCond()
	require.Eventually(t, cond, 5*time.Second, 50*time.Millisecond)
}
