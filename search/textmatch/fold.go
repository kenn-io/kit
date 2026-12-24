// Package textmatch finds typed text in stored text when the two differ in
// case, accents, or encoding.
//
// Case never matters. Latin and Greek letters match with or without accents,
// ё matches е, ø matches o, đ matches d, ł matches l, and ß matches ss.
// Full-width letters and digits match normal ones. Marks in other scripts
// count, so か doesn't find がっこう and и doesn't find Зайка. Composed and
// decomposed text give the same answer.
//
// A mark that never composes with its letter is matched as a separate
// character: नमस finds नमस्ते, and क finds क़.
//
// Find locates a match in the original text, whole or read in pieces. Fold
// returns a form that a database can store and search as a plain substring.
// Both apply the same rule.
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
	if s[0] < utf8.RuneSelf && (len(s) > 1 && s[1] < utf8.RuneSelf || len(s) == 1 && eof) {
		if s[0] >= 'A' && s[0] <= 'Z' {
			i := s[0] - 'A'
			return "abcdefghijklmnopqrstuvwxyz"[i : i+1], 1
		}
		return s[:1], 1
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
