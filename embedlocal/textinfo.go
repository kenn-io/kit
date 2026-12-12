package embedlocal

import "go.kenn.io/kit/internal/embedassets"

// TextInfo describes a built-in text model's input and output.
type TextInfo struct {
	Name                        string
	Dimensions, MaxTokens       int
	QueryPrefix, DocumentPrefix string
}

// TextInfoFor returns the catalog facts for a text model or alias.
// The empty name selects the default text model.
func TextInfoFor(name string) (TextInfo, bool) {
	if name == "" {
		name = TextModel
	}
	spec, ok := embedassets.LookupModel(name)
	if !ok || spec.Text == nil {
		return TextInfo{}, false
	}
	return TextInfo{Name: spec.Name, Dimensions: spec.Text.Dimensions, MaxTokens: spec.Text.MaxTokens, QueryPrefix: spec.Text.QueryPrefix, DocumentPrefix: spec.Text.DocumentPrefix}, true
}
