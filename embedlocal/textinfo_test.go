package embedlocal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTextInfoFor(t *testing.T) {
	nomic, ok := TextInfoFor("")
	require.True(t, ok)
	assert.Equal(t, TextModel, nomic.Name)
	arctic, ok := TextInfoFor("snowflake-arctic-embed:xs")
	require.True(t, ok)
	assert.Equal(t, ArcticXSModel, arctic.Name)
	_, ok = TextInfoFor(FaceModel)
	assert.False(t, ok)
}
