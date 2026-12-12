package embedlocal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedassets"
)

func TestTextInfoFor(t *testing.T) {
	nomic, ok := TextInfoFor("")
	require.True(t, ok)
	assert.Equal(t, TextInfo{Name: TextModel, Dimensions: 768, MaxTokens: 2048, QueryPrefix: "search_query: ", DocumentPrefix: "search_document: "}, nomic)
	ref, ok := TextInfoFor("  " + embedassets.DefaultTextHFRef + "  ")
	require.True(t, ok)
	assert.Equal(t, nomic, ref)
	arctic, ok := TextInfoFor(ArcticXSModel)
	require.True(t, ok)
	assert.Equal(t, TextInfo{Name: ArcticXSModel, Dimensions: 384, MaxTokens: 512, QueryPrefix: "Represent this sentence for searching relevant passages: "}, arctic)
	_, ok = TextInfoFor(FaceModel)
	assert.False(t, ok)
}
