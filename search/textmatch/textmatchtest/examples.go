// Package textmatchtest provides shared examples for search implementations.
package textmatchtest

import (
	_ "embed"
	"encoding/json"

	"golang.org/x/text/unicode/norm"
)

//go:embed examples.json
var data []byte

// Example states whether Query should find Text.
type Example struct {
	Query string `json:"query"`
	Text  string `json:"text"`
	Match bool   `json:"match"`
}

// Examples varies the normalization of the query and text independently.
func Examples() []Example {
	var examples, out []Example
	if err := json.Unmarshal(data, &examples); err != nil {
		panic(err)
	}
	for _, e := range examples {
		for _, q := range forms(e.Query) {
			for _, s := range forms(e.Text) {
				out = append(out, Example{q, s, e.Match})
			}
		}
	}
	return out
}

func forms(s string) []string {
	a, b := norm.NFC.String(s), norm.NFD.String(s)
	if a == b {
		return []string{a}
	}
	return []string{a, b}
}
