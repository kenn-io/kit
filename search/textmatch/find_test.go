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
		start, end, _ := textmatch.Find(text, e.Query, true)
		require.Equal(t, e.Match, start >= 0, "%+v", e)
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
			}
			require.Equal(t, start, a, "%+v cuts %v", e, cuts)
			if e.Match {
				require.Equal(t, end, off+b, "%+v cuts %v", e, cuts)
			}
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
		{"a", "ß", "s"},
		{"Ａß", "u\u0308", "ü"},
		{"", "１２", "12"},
		{"a", "q\u0301", "q"},
		{"За", "й", "й"},
		{" ﾞ ｶ ", "_ｶﾞ", "_ｶ"},
		{" ㅏ ㄱ ", "_ㄱㅏ", "_ㄱ"},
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

func BenchmarkFind(b *testing.B) {
	const size = 1 << 20
	const line = "В журнале нет новых сообщений. Η αναζήτηση ολοκληρώθηκε. 検索結果がありません。 Straße für Fußgänger.\n"
	var varied strings.Builder
	for i := 0; varied.Len()+7 <= size; i++ {
		varied.WriteRune('一' + rune(i%20992))
		varied.WriteRune('а' + rune(i%32))
		varied.WriteRune('α' + rune(i%25))
	}
	for _, tc := range []struct{ name, text, frequent string }{
		{"Varied", varied.String() + strings.Repeat(" ", size-varied.Len()), "о"},
		{"Repeated", strings.Repeat(line, size/len(line)) + strings.Repeat(" ", size%len(line)), "о"},
		{"English", "Search through the latest messages in this conversation.", "e"},
		{"Russian", "В журнале нет новых сообщений.", "о"},
	} {
		for _, query := range []string{"отсутствует", tc.frequent} {
			b.Run(tc.name+"/"+query, func(b *testing.B) {
				b.SetBytes(int64(len(tc.text)))
				for b.Loop() {
					off := 0
					for cut := 0; cut < len(tc.text); {
						cut = min(cut+4096, len(tc.text))
						for off < cut {
							start, _, resume := textmatch.Find(tc.text[off:cut], query, cut == len(tc.text))
							off += resume
							if start < 0 {
								break
							}
						}
					}
				}
			})
		}
	}
}

func TestFindAcrossBatches(t *testing.T) {
	for _, tc := range []struct{ prefix, hit, query string }{
		{"а", "ßй", "ssй"},
		{"か", "か\u3099", "が"},
		{"и", "и\u0306", "й"},
		{"가", "각", "각"},
	} {
		prefix := strings.Repeat(tc.prefix, 259/len(tc.prefix))
		text := prefix + tc.hit + prefix
		start, end, resume := textmatch.Find(text, tc.query, false)
		require.Equal(t, len(prefix), start)
		require.Equal(t, len(prefix+tc.hit), end)
		require.Equal(t, end, resume)
	}
}
