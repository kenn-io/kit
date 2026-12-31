// Package textmatch finds typed text in stored text when the two differ in
// case, accents, or encoding.
//
// search/AGENTS.md states the matching rule.
package textmatch

import (
	"strings"
	"sync"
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
		if n := asciiRun(text, true); n > 0 {
			writeASCII(&out, text[:n])
			text = text[n:]
			continue
		}
		part, n := next(text, true, fold)
		out.WriteString(part)
		text = text[n:]
	}
	return out.String()
}

// asciiRun returns the length of the leading ASCII bytes that only need
// lowercasing. Leave the last byte for a possible accent unless we know
// what follows it or have reached EOF.
func asciiRun(s string, atEOF bool) int {
	n := 0
	for n < len(s) && s[n] < utf8.RuneSelf {
		n++
	}
	if n > 0 && (n < len(s) || !atEOF) {
		n--
	}
	return n
}

func lowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + 'a' - 'A'
	}
	return b
}

// writeASCII writes s, which is all ASCII, in lowercase. It copies the bytes
// between capitals together and allocates nothing of its own.
func writeASCII(out *strings.Builder, s string) {
	start := 0
	for i := range len(s) {
		if lower := lowerASCII(s[i]); lower != s[i] {
			if i > start {
				out.WriteString(s[start:i])
			}
			out.WriteByte(lower)
			start = i + 1
		}
	}
	if start < len(s) {
		out.WriteString(s[start:])
	}
}

// next returns a folded segment and its original byte length, or zero
// when the caller needs more bytes to finish the segment.
func next(s string, eof bool, fold cases.Caser) (string, int) {
	if len(s) > 1 && s[0] < utf8.RuneSelf && s[1] < utf8.RuneSelf {
		return ascii(s), 1
	}
	r, size := utf8.DecodeRuneInString(s)
	after, _ := utf8.DecodeRuneInString(s[size:])
	if after < utf8.RuneSelf || simpleLetter(after) || size == len(s) && eof {
		if r < utf8.RuneSelf {
			return ascii(s), 1
		}
		if simpleLetter(r) {
			if r < tableSize {
				return letters()[r], size
			}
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

func ascii(s string) string {
	if lower := lowerASCII(s[0]); lower != s[0] {
		i := lower - 'a'
		return "abcdefghijklmnopqrstuvwxyz"[i : i+1]
	}
	return s[:1]
}

const tableSize = 0x2100

// Cache only characters that can start a segment without joining the previous letter.
var letters = sync.OnceValue(alphabet)

func alphabet() []string {
	fold := cases.Fold()
	table := make([]string, tableSize)
	for i := range table {
		table[i] = singleFold(rune(i), fold)
	}
	return table
}

func singleFold(r rune, fold cases.Caser) string {
	if r < utf8.RuneSelf || unicode.Is(unicode.M, r) || !norm.NFC.PropertiesString(string(r)).BoundaryBefore() {
		return ""
	}
	return foldSegment(string(r), fold)
}

// The ranges beyond the table start new segments and fold to themselves.
func simpleLetter(r rune) bool {
	return r < tableSize && letters()[r] != "" ||
		r >= 0x4e00 && r <= 0x9fff ||
		cjkPunctuation(r) ||
		r >= 0x3041 && r <= 0x3096 ||
		r >= 0x30a0 && r <= 0x30ff ||
		r >= 0xac00 && r <= 0xd7a3
}

func cjkPunctuation(r rune) bool {
	return r >= 0x3000 && r <= 0x3029 ||
		r >= 0xff01 && r <= 0xff0f ||
		r >= 0xff1a && r <= 0xff20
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
