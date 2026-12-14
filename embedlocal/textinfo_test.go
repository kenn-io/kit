package embedlocal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedassets"
)

func TestTextInfoFor(t *testing.T) {
	nomic := TextInfo{Name: TextModel, Dimensions: 768, MaxTokens: 2048, QueryPrefix: "search_query: ", DocumentPrefix: "search_document: "}
	for _, tc := range []struct {
		name string
		want TextInfo
	}{
		{"", nomic},
		{"nomic-embed-text", nomic},
		{"nomic-embed-text:latest", nomic},
		{"nomic-embed-text:v1.5", nomic},
		{embedassets.DefaultTextHFRef, nomic},
		{Granite30MModel, TextInfo{Name: Granite30MModel, Dimensions: 384, MaxTokens: 512}},
		{Nemotron35Embed8BModel, TextInfo{Name: Nemotron35Embed8BModel, Dimensions: 4096, MaxTokens: 32768, QueryPrefix: "query: ", DocumentPrefix: "passage: "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info, ok := TextInfoFor(" " + tc.name + " ")
			require.True(t, ok)
			assert.Equal(t, tc.want, info)
		})
	}
}
