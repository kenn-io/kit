// Package cellwidth adapts ANSI layout for Unicode prepended marks.
package cellwidth

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

func IsMark(r rune) bool {
	return unicode.Is(unicode.Prepended_Concatenation_Mark, r)
}

func Width(s string) int {
	if strings.ContainsFunc(s, IsMark) {
		s, _ = encode(s, 'α', '界')
	}
	return ansi.StringWidth(s)
}

// ANSI measures a cluster starting with a prepended mark as zero cells.
// Substitute a single rune the width of the base, keeping the cluster intact
// across line breaks. Encode literal substitutes too so they round-trip.
// The tail needs its own queue because truncation discards a suffix of s.
func Layout(s, tail string, layout func(string, string) string) string {
	if !strings.ContainsFunc(s, IsMark) && !strings.ContainsFunc(tail, IsMark) {
		return layout(s, tail)
	}
	body, original := encode(s, 'α', '界')
	end, suffix := encode(tail, 'β', '海')
	var out strings.Builder
	for _, r := range layout(body, end) {
		switch r {
		case 'α', '界':
			out.WriteString(original[0])
			original = original[1:]
		case 'β', '海':
			out.WriteString(suffix[0])
			suffix = suffix[1:]
		default:
			out.WriteRune(r)
		}
	}
	return out.String()
}

func encode(s string, narrow, wide rune) (string, []string) {
	var out strings.Builder
	var originals []string
	for len(s) > 0 {
		i := strings.IndexFunc(s, func(r rune) bool {
			return IsMark(r) || r == 'α' || r == '界' || r == 'β' || r == '海'
		})
		if i < 0 {
			out.WriteString(s)
			break
		}
		out.WriteString(s[:i])
		cluster, _ := ansi.FirstGraphemeCluster(s[i:], ansi.GraphemeWidth)
		s = s[i+len(cluster):]
		switch ansi.StringWidth(strings.TrimLeftFunc(cluster, IsMark)) {
		case 1:
			out.WriteRune(narrow)
		case 2:
			out.WriteRune(wide)
		default:
			out.WriteString(cluster)
			continue
		}
		originals = append(originals, cluster)
	}
	return out.String(), originals
}
