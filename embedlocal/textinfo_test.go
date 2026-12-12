package embedlocal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/kit/internal/embedassets"
)

func TestTextInfoFor(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  TextInfo
		found bool
	}{
		{"", TextInfo{Name: TextModel, Dimensions: 768, MaxTokens: 2048, QueryPrefix: "search_query: ", DocumentPrefix: "search_document: "}, true},
		{"  " + embedassets.DefaultTextHFRef + "  ", TextInfo{Name: TextModel, Dimensions: 768, MaxTokens: 2048, QueryPrefix: "search_query: ", DocumentPrefix: "search_document: "}, true},
		{ArcticXSModel, TextInfo{Name: ArcticXSModel, Dimensions: 384, MaxTokens: 512, QueryPrefix: "Represent this sentence for searching relevant passages: "}, true},
		{FaceModel, TextInfo{}, false},
	} {
		t.Run(tc.input, func(t *testing.T) {
			info, ok := TextInfoFor(tc.input)
			assert.Equal(t, tc.found, ok)
			assert.Equal(t, tc.want, info)
		})
	}
}
