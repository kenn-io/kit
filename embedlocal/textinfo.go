package embedlocal

import "go.kenn.io/kit/internal/embedassets"

// TextInfo describes a built-in text model's input and output.
type TextInfo struct {
	Name                        string
	Dimensions, MaxTokens       int
	QueryPrefix, DocumentPrefix string
}

// TextInfoFor returns facts for a built-in text model.
func TextInfoFor(name string) (TextInfo, bool) {
	if embedassets.IsDefaultTextAlias(name) || name == embedassets.DefaultTextHFRef {
		return TextInfo{Name: TextModel, Dimensions: 768, MaxTokens: 2048, QueryPrefix: "search_query: ", DocumentPrefix: "search_document: "}, true
	}
	if name == Granite30MModel {
		return TextInfo{Name: Granite30MModel, Dimensions: 384, MaxTokens: 512}, true
	}
	return TextInfo{}, false
}
