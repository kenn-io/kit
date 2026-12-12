package embedlocal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTextInfoFor(t *testing.T) {
	nomic, ok := TextInfoFor("")
	require.True(t, ok)
	assert.Equal(t, TextInfo{Name: TextModel, Dimensions: 768, MaxTokens: 2048, QueryPrefix: "search_query: ", DocumentPrefix: "search_document: "}, nomic)
	arctic, ok := TextInfoFor("snowflake-arctic-embed:xs")
	require.True(t, ok)
	assert.Equal(t, TextInfo{Name: ArcticXSModel, Dimensions: 384, MaxTokens: 512, QueryPrefix: "Represent this sentence for searching relevant passages: "}, arctic)
	_, ok = TextInfoFor(FaceModel)
	assert.False(t, ok)
}
