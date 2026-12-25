// Package textcut shortens text without splitting a letter or emoji. A whole
// character is a Unicode extended grapheme cluster (UAX #29).
//
// The functions add no ending: a caller that appends one subtracts its length
// from the limit. They leave invalid UTF-8 bytes as they are. For terminal
// columns, use tui/termtext.
package textcut

import (
	"unicode/utf8"

	"github.com/clipperhouse/uax29/v2/graphemes"
)

// PrefixBytes returns the longest prefix of s made of whole characters that is
// at most limit bytes long.
func PrefixBytes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	end := 0
	for clusters := graphemes.FromString(s); clusters.Next() && clusters.End() <= limit; {
		end = clusters.End()
	}
	return s[:end]
}

// PrefixRunes returns the longest prefix of s made of whole characters that is
// at most limit code points long.
func PrefixRunes(s string, limit int) string {
	end, count := 0, 0
	for clusters := graphemes.FromString(s); clusters.Next(); end = clusters.End() {
		count += utf8.RuneCountInString(clusters.Value())
		if count > limit {
			break
		}
	}
	return s[:end]
}
