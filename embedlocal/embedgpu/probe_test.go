package embedgpu

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCapability(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
		ok   bool
	}{
		{"7.5", 75, true},
		{"8.6", 86, true},
		{"8.9", 89, true},
		{"10.0", 100, true},
		{"10.3", 103, true},
		{"12.0", 120, true},
		{"12.1", 121, true},
		{"", 0, false},
		{"8", 0, false},
		{"8.10", 0, false},
		{"-1.0", 0, false},
		{"a.b", 0, false},
	} {
		got, ok := Capability(tc.in)
		assert.Equal(t, tc.ok, ok, tc.in)
		assert.Equal(t, tc.want, got, tc.in)
	}
}

func TestCompareVersion(t *testing.T) {
	assert.Negative(t, CompareVersion("575.51", "580.88"))
	assert.Zero(t, CompareVersion("580.88", "580.88.0"))
	assert.Positive(t, CompareVersion("590.48.01", "580.88"))
	assert.Positive(t, CompareVersion("590.100", "590.48.01"))
}
