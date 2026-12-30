package textmatch_test

import (
	"fmt"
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

func TestFindLongMarks(t *testing.T) {
	accents := "a" + strings.Repeat("\u0301", 8192)
	for _, tc := range []struct{ text, query string }{
		{accents + " needle", "needle"},
		{accents + " apple", "apple"},
		{"क" + strings.Repeat("\u0940", 8192) + " needle", "needle"},
		// The second piece ends after the first byte of é.
		{"h" + strings.Repeat("\u0301", 511) + "éllo", "hello"},
	} {
		start, end, _ := textmatch.Find(tc.text, tc.query, true)
		require.GreaterOrEqual(t, start, 0)
		off := 0
		for cut := 0; cut < len(tc.text); {
			cut = min(cut+512, len(tc.text))
			require.Less(t, cut-off, 2048)
			a, b, r := textmatch.Find(tc.text[off:cut], tc.query, cut == len(tc.text))
			if a >= 0 {
				require.Equal(t, []int{start, end}, []int{off + a, off + b})
				break
			}
			require.Less(t, cut, len(tc.text), "missed %q", tc.query)
			off += r
		}
	}
}

func TestFindCompleteMarks(t *testing.T) {
	text := "a" + strings.Repeat("\u0301", 600) + "b tail"
	start, end, _ := textmatch.Find(text, "ab", false)
	require.Equal(t, []int{0, 1202}, []int{start, end})
	start, _, _ = textmatch.Find(text, "\u0301", false)
	require.Equal(t, -1, start)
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

func TestFindASCIIRuns(t *testing.T) {
	for _, n := range []int{1, 2, 3, 6, 7, 8, 757} {
		prefix := strings.Repeat("x", n)
		for _, tc := range []struct{ hit, query string }{
			{"NEEDLE", "needle"},
			{"ßEND", "send"},
			{"CAFE\u0301", "café"},
			{"A" + strings.Repeat("b", 600) + "C", "a" + strings.Repeat("B", 600) + "c"},
		} {
			text := prefix + tc.hit
			start, end, resume := textmatch.Find(text+" more text", tc.query, false)
			require.Equal(t, []int{n, len(text), len(text)}, []int{start, end, resume}, "prefix %d, hit %q", n, tc.hit)
			start, _, resume = textmatch.Find(text, tc.query, false)
			require.Equal(t, -1, start)
			require.Equal(t, n, resume, "prefix %d, hit %q", n, tc.hit)
		}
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

func TestFindLongQuery(t *testing.T) {
	const word = "ошибка "
	query := strings.Repeat(word, 20) + "Maß"
	// The words before the match share its beginning, and its last letter folds
	// to more than one byte.
	for _, lead := range []int{0, 1, 7, 19, 20, 21, 50} {
		before := strings.Repeat(word, lead)
		text := before + query + "e\u0301" + strings.Repeat(word, 50)
		for _, q := range []string{query, query[:len(query)-len("ß")] + "s"} {
			start, end, resume := textmatch.Find(text, q, true)
			want := len(before + query)
			require.Equal(t, []int{len(before), want, want}, []int{start, end, resume}, "lead %d, %q", lead, q)
		}
		start, _, resume := textmatch.Find(before+query[:len(word)*20], query, false)
		require.Equal(t, -1, start, "lead %d", lead)
		require.Equal(t, len(before), resume, "lead %d", lead)
	}
}

func BenchmarkFind(b *testing.B) {
	const size = 1 << 20
	const line = "В журнале нет новых сообщений. Η αναζήτηση ολοκληρώθηκε. 検索結果がありません。 Straße für Fußgänger.\n"
	const samples = "Zażółć. Україна! שלום, עולם. رسالة، جديدة؟ 日本語。中文，한국어. हिन्दी ไทย عَرَبِيّ "
	var varied strings.Builder
	for i := 0; varied.Len()+7+len(samples) <= size; i++ {
		if i%32 == 0 {
			varied.WriteString(samples)
		}
		varied.WriteRune('一' + rune(i%20992))
		varied.WriteRune('а' + rune(i%32))
		varied.WriteRune('α' + rune(i%25))
	}
	for _, tc := range []struct{ name, text, frequent string }{
		{"Varied", varied.String() + strings.Repeat(" ", size-varied.Len()), "о"},
		{"Repeated", strings.Repeat(line, size/len(line)) + strings.Repeat(" ", size%len(line)), "о"},
		{"ASCII1", strings.Repeat("E", 32768), "e"},
		{"ASCII2", strings.Repeat("1E", 32768/2), "e"},
		{"ASCII20", strings.Repeat("1234567890123456789E", 32768/20), "e"},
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

	// One call over log lines that each begin like the queries do. A line's
	// number ends it, so the last bytes occur once: the search reads all the
	// text and MB/s shows whether the query's length slows it.
	var log strings.Builder
	for i := 0; log.Len() < size; i++ {
		fmt.Fprintf(&log, "connection refused: error %d\n", i)
	}
	text := log.String()
	for _, n := range []int{10, 100, 1000, 4000} {
		match := text[len(text)-n:]
		for _, tc := range []struct {
			name, query string
			found       bool
		}{
			{"match", match, true},
			{"absent", match[:n-1] + "!", false},
		} {
			b.Run(fmt.Sprintf("Long/%d/%s", n, tc.name), func(b *testing.B) {
				b.SetBytes(int64(len(text)))
				for b.Loop() {
					start, _, _ := textmatch.Find(text, tc.query, true)
					require.Equal(b, tc.found, start >= 0)
				}
			})
		}
	}
}
