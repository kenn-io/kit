package vectorliteral

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	got, err := Parse("[1, 0.5, -2.25]")
	require.NoError(t, err)
	assert.Equal(t, []float32{1, 0.5, -2.25}, got)

	empty, err := Parse("[]")
	require.NoError(t, err)
	assert.Nil(t, empty)

	for _, bad := range []string{"", "1,2", "[1,nope]"} {
		_, err := Parse(bad)
		require.Error(t, err, "input %q", bad)
	}
}
