// Package textcut shortens text without splitting a character, meaning a
// Unicode extended grapheme cluster (UAX #29), such as an accented letter or
// an emoji.
//
// To add an ending such as "..." when s is over the limit, cut s to the limit
// minus the ending's length, then append the ending. If the ending itself is
// over the limit, cut s to the limit and leave the ending off.
//
// Invalid UTF-8 bytes are kept unchanged. To fit text to terminal columns, use
// tui/termtext.
package textcut

import (
	"unicode/utf8"

	"github.com/clipperhouse/uax29/v2/graphemes"
)

// PrefixBytes returns as many whole characters from the start of s as fit in
// limit bytes.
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

// PrefixRunes returns as many whole characters from the start of s as fit in
// limit code points.
func PrefixRunes(s string, limit int) string {
	if len(s) <= limit { // no string has more code points than bytes
		return s
	}
	end, count := 0, 0
	for clusters := graphemes.FromString(s); clusters.Next(); end = clusters.End() {
		count += utf8.RuneCountInString(clusters.Value())
		if count > limit {
			break
		}
	}
	return s[:end]
}
