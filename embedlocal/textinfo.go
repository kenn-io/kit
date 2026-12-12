package embedlocal

import (
	"strings"

	"go.kenn.io/kit/internal/embedassets"
)

// TextInfo describes a built-in text model's input and output.
type TextInfo struct {
	Name                        string
	Dimensions, MaxTokens       int
	QueryPrefix, DocumentPrefix string
}

// TextInfoFor returns facts for a built-in text model or alias.
func TextInfoFor(name string) (TextInfo, bool) {
	if embedassets.IsDefaultTextAlias(strings.TrimSpace(name)) || strings.TrimSpace(name) == embedassets.DefaultTextHFRef {
		return TextInfo{Name: TextModel, Dimensions: 768, MaxTokens: 2048, QueryPrefix: "search_query: ", DocumentPrefix: "search_document: "}, true
	}
	if spec, ok := embedassets.LookupModel(name); ok && spec.Name == ArcticXSModel {
		return TextInfo{Name: ArcticXSModel, Dimensions: 384, MaxTokens: 512, QueryPrefix: "Represent this sentence for searching relevant passages: "}, true
	}
	return TextInfo{}, false
}
