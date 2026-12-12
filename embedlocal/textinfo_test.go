package embedlocal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTextInfoForGranite(t *testing.T) {
	info, ok := TextInfoFor(Granite30MModel)
	require.True(t, ok)
	assert.Equal(t, TextInfo{Name: Granite30MModel, Dimensions: 384, MaxTokens: 512}, info)
}
