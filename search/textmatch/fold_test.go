package textmatch

import (
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

func TestSimpleLetters(t *testing.T) {
	fold := cases.Fold()
	for r := rune(0); r <= utf8.MaxRune; r++ {
		if !simpleLetter(r) {
			continue
		}
		s := string(r)
		require.False(t, unicode.Is(unicode.M, r), "%U", r)
		require.Equal(t, 1, norm.NFC.NextBoundaryInString("a"+s, true), "%U", r)
		require.Equal(t, foldSegment(s, fold), Fold(s), "%U", r)
	}
}

func TestFoldASCIIRuns(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"\x00Z\x7f", "\x00z\x7f"},
		{"Plain ASCII, 123", "plain ascii, 123"},
		{"E\u0301", "e"},
		{"ABC\xffDEF", "abc\ufffddef"},
	} {
		require.Equal(t, tc.want, Fold(tc.text), "%q", tc.text)
	}
}
