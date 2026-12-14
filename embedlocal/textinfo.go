package embedlocal

import (
	"strings"

	"go.kenn.io/kit/internal/embedassets"
)

// TextInfo describes a built-in text model's input and output. MaxTokens is
// the model provider's recommended input limit; the server may accept more.
type TextInfo struct {
	Name                        string
	Dimensions, MaxTokens       int
	QueryPrefix, DocumentPrefix string
}

// TextInfoFor returns facts for a built-in text model.
// An empty name and the Nomic aliases return Nomic's facts. Callers that set
// Options.DefaultModel to another model should pass that model's name.
func TextInfoFor(name string) (TextInfo, bool) {
	name = strings.TrimSpace(name)
	if embedassets.IsDefaultTextAlias(name) || name == embedassets.DefaultTextHFRef {
		return TextInfo{Name: TextModel, Dimensions: 768, MaxTokens: 2048, QueryPrefix: "search_query: ", DocumentPrefix: "search_document: "}, true
	}
	if name == Granite30MModel {
		return TextInfo{Name: Granite30MModel, Dimensions: 384, MaxTokens: 512}, true
	}
	if name == Nemotron35Embed8BModel {
		return TextInfo{Name: Nemotron35Embed8BModel, Dimensions: 4096, MaxTokens: 32768, QueryPrefix: "query: ", DocumentPrefix: "passage: "}, true
	}
	return TextInfo{}, false
}
