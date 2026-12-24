// Package textmatch finds typed text in stored text when the two differ in
// case, accents, or encoding.
//
// search/AGENTS.md states the matching rule.
package textmatch

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
	"golang.org/x/text/width"
)

// Fold returns the form to store and compare for substring searches. Fold both
// sides: text matches query when Fold(text) contains a nonempty Fold(query).
// Offsets in the result don't apply to text; use Find for those.
func Fold(text string) string {
	var out strings.Builder
	out.Grow(len(text))
	fold := cases.Fold()
	for len(text) > 0 {
		part, n := next(text, true, fold)
		out.WriteString(part)
		text = text[n:]
	}
	return out.String()
}

// next returns a folded segment and its original byte length, or zero
// when the caller needs more bytes to finish the segment.
func next(s string, eof bool, fold cases.Caser) (string, int) {
	r, size := utf8.DecodeRuneInString(s)
	after, _ := utf8.DecodeRuneInString(s[size:])
	if after < utf8.RuneSelf || simpleLetter(after) || size == len(s) && eof {
		switch {
		case r >= 'A' && r <= 'Z':
			i := r - 'A'
			return "abcdefghijklmnopqrstuvwxyz"[i : i+1], 1
		case r < utf8.RuneSelf:
			return s[:1], 1
		case r >= 0xc0 && r <= 0xff:
			return latin[r-0xc0], size
		case r >= 'Α' && r <= 'я':
			return greekCyrillic[r-'Α'], size
		case simpleLetter(r):
			return s[:size], size
		}
	}
	n := norm.NFC.NextBoundaryInString(s, eof)
	// NFC can finish a letter like q before a noncomposing accent.
	for n > 0 && n < len(s) {
		if !eof && !utf8.FullRuneInString(s[n:]) {
			return "", 0
		}
		r, size := utf8.DecodeRuneInString(s[n:])
		if !unicode.Is(unicode.M, r) {
			break
		}
		n += size
	}
	if n <= 0 || n == len(s) && !eof {
		return "", 0
	}
	return foldSegment(s[:n], fold), n
}

// Build the small alphabets from the same rule as compound letters.
var (
	latin         = alphabet(0xc0, 0xff)
	greekCyrillic = alphabet('Α', 'я')
)

func alphabet(first, last rune) []string {
	fold := cases.Fold()
	letters := make([]string, last-first+1)
	for r := first; r <= last; r++ {
		letters[r-first] = foldSegment(string(r), fold)
	}
	return letters
}

// These ranges start new NFC segments and contain no combining marks.
// Outside the two alphabets above, each character folds to itself.
func simpleLetter(r rune) bool {
	return r >= 0xc0 && r <= 0xff ||
		r >= 'Α' && r <= 'я' ||
		r >= 0x4e00 && r <= 0x9fff ||
		r >= 0x3041 && r <= 0x3096 ||
		r >= 0x30a1 && r <= 0x30fa ||
		r >= 0xac00 && r <= 0xd7a3
}

func foldSegment(s string, fold cases.Caser) string {
	var base rune
	stripped := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			if unicode.IsLetter(base) && (unicode.In(base, unicode.Latin, unicode.Greek) || base == 'е' && r == '\u0308') {
				return -1
			}
			return r
		}
		if p := width.LookupRune(r); p.Kind() == width.EastAsianFullwidth && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			r = p.Narrow()
		}
		base = unicode.ToLower(r)
		switch base {
		case 'ø':
			return 'o'
		case 'đ':
			return 'd'
		case 'ł':
			return 'l'
		}
		return base
	}, norm.NFD.String(s))
	return norm.NFC.String(fold.String(stripped))
}
