package textmatch_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"golang.org/x/text/unicode/norm"

	"go.kenn.io/kit/search/textmatch"
	"go.kenn.io/kit/search/textmatch/textmatchtest"
)

func TestFind(t *testing.T) {
	for _, e := range textmatchtest.Examples() {
		text := "Dr. " + e.Text + "..."
		require.Equal(t, e.Match, strings.Contains(textmatch.Fold(text), textmatch.Fold(e.Query)), "%+v", e)
		start, end, resume := textmatch.Find(text, e.Query, true)
		require.Equal(t, e.Match, start >= 0, "%+v", e)
		if e.Match {
			require.Equal(t, end, resume)
		}
		check := func(cuts []int) {
			off := 0
			for _, cut := range cuts {
				a, b, r := textmatch.Find(text[off:cut], e.Query, false)
				if a >= 0 {
					require.Equal(t, []int{start, end, end}, []int{off + a, off + b, off + r}, "%+v split %d", e, cut)
					return
				}
				off += r
			}
			a, b, _ := textmatch.Find(text[off:], e.Query, true)
			if a >= 0 {
				a += off
				b += off
			}
			require.Equal(t, []int{start, end}, []int{a, b}, "%+v cuts %v", e, cuts)
		}
		var cuts []int
		for i := 0; i <= len(text); i++ {
			check([]int{i})
			cuts = append(cuts, i)
		}
		check(cuts)
	}
}

func TestRanges(t *testing.T) {
	for _, tc := range []struct{ prefix, hit, query string }{
		{"Dr. ", "Müller", "muller"},
		{"a", "ß", "s"},
		{"Ａß", "u\u0308", "ü"},
		{"", "１２", "12"},
		{"a", "q\u0301", "q"},
		{"За", "й", "й"},
	} {
		text := strings.Repeat(tc.prefix+tc.hit, 2)
		off := 0
		for range 2 {
			a, b, r := textmatch.Find(text[off:], tc.query, true)
			require.Equal(t, len(tc.prefix), a)
			require.Equal(t, len(tc.prefix+tc.hit), b)
			require.Equal(t, b, r)
			off += r
		}
	}
}

func TestResume(t *testing.T) {
	for _, tc := range []struct {
		text, query string
		resume      int
	}{
		{"abc", "", 3},
		{"abc", "xyz", 2},
		{"abc", "bcd", 1},
		{"aßx", "ssxy", 1},
	} {
		a, _, r := textmatch.Find(tc.text, tc.query, false)
		require.Equal(t, -1, a)
		require.Equal(t, tc.resume, r)
	}
}

func TestFoldRunes(t *testing.T) {
	for r := rune(0); r <= utf8.MaxRune; r++ {
		s := string(r)
		got := textmatch.Fold(s)
		if other := textmatch.Fold(norm.NFD.String(s)); other != got {
			require.Equal(t, got, other, "%U", r)
		}
		if again := textmatch.Fold(got); again != got {
			require.Equal(t, got, again, "%U", r)
		}
	}
}
