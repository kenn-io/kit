// Package words splits Go identifiers and environment variable names into words.
package words

import (
	"strings"
	"unicode"
)

// Split returns the lowercase words of a camelCase, snake_case, or mixed name.
// An acronym is one word, so HTTPTimeout gives http and timeout. With digits,
// a run of digits is a word of its own; otherwise it belongs to the word
// around it.
func Split(name string, digits bool) []string {
	runes := []rune(name)
	var words []string
	start := 0
	for i := 1; i <= len(runes); i++ {
		if i < len(runes) {
			atDigits := digits && unicode.IsDigit(runes[i-1]) != unicode.IsDigit(runes[i])
			if !atDigits && !boundary(runes, i) {
				continue
			}
		}
		if word := strings.ToLower(strings.Trim(string(runes[start:i]), "_")); word != "" {
			words = append(words, word)
		}
		start = i
	}
	return words
}

// boundary reports whether a new word starts at runes[i]: next to an
// underscore, at a lower-to-upper change, or at the last capital of an
// acronym followed by a lowercase letter.
func boundary(runes []rune, i int) bool {
	prev, cur := runes[i-1], runes[i]
	return prev == '_' || cur == '_' ||
		unicode.IsUpper(cur) && (!unicode.IsUpper(prev) || i+1 < len(runes) && unicode.IsLower(runes[i+1]))
}
