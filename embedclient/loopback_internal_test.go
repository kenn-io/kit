package embedclient

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLoopbackHostIgnoresCaseAndTrailingDot(t *testing.T) {
	for _, host := range []string{"localhost", "LOCALHOST", "localhost.", "LocalHost.", "127.0.0.1", "::1"} {
		assert.True(t, loopbackHost(host), host)
	}
	for _, host := range []string{"example.com", "localhost.example.com", "10.0.0.1", ""} {
		assert.False(t, loopbackHost(host), host)
	}
}
