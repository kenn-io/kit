package embedlocal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedassets"
)

func TestTextInfoForGranite(t *testing.T) {
	info, ok := TextInfoFor(Granite30MModel)
	require.True(t, ok)
	assert.Equal(t, TextInfo{Name: Granite30MModel, Dimensions: 384, MaxTokens: 512}, info)
}

func TestTextInfoForNomic(t *testing.T) {
	want := TextInfo{Name: TextModel, Dimensions: 768, MaxTokens: 2048, QueryPrefix: "search_query: ", DocumentPrefix: "search_document: "}
	for _, name := range []string{"", "nomic-embed-text", "nomic-embed-text:latest", "nomic-embed-text:v1.5", embedassets.DefaultTextHFRef} {
		t.Run(name, func(t *testing.T) {
			info, ok := TextInfoFor(" " + name + " ")
			require.True(t, ok)
			assert.Equal(t, want, info)
		})
	}
	info, ok := TextInfoFor(" " + Granite30MModel + " ")
	require.True(t, ok)
	assert.Equal(t, 384, info.Dimensions)
}
