package textcut

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

func TestPrefix(t *testing.T) {
	const family = "👨\u200d👩\u200d👧"
	const flag = "🇯🇵"
	tests := []struct {
		name  string
		cut   func(string, int) string
		in    string
		limit int
		want  string
	}{
		{"bytes inside a letter", PrefixBytes, "日本語のコマンド", 10, "日本語"},
		{"runes inside an accented letter", PrefixRunes, "cafe\u0301!", 4, "caf"},
		{"bytes inside a family", PrefixBytes, "a" + family, len(family), "a"},
		{"bytes keeping a family", PrefixBytes, family + "a", len(family), family},
		{"runes inside a family", PrefixRunes, "a" + family, 5, "a"},
		{"runes keeping a family", PrefixRunes, family + "a", 5, family},
		{"bytes inside a flag", PrefixBytes, "a" + flag, 5, "a"},
		{"runes inside a flag", PrefixRunes, "a" + flag, 2, "a"},
		{"bytes exact fit", PrefixBytes, "日本", 6, "日本"},
		{"runes exact fit", PrefixRunes, "日本", 2, "日本"},
		{"bytes zero", PrefixBytes, "a", 0, ""},
		{"runes zero", PrefixRunes, "a", 0, ""},
		{"bytes negative", PrefixBytes, "a", -1, ""},
		{"runes negative", PrefixRunes, "a", -1, ""},
		{"bytes invalid input", PrefixBytes, "a\xffbc", 3, "a\xffb"},
		{"runes invalid input", PrefixRunes, "a\xffbc", 3, "a\xffb"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.cut(tt.in, tt.limit))
		})
	}
}

func TestPrefixEveryLimit(t *testing.T) {
	clusters := []string{"a", "é", "日", "e\u0301", "👨\u200d👩\u200d👧", "🇯🇵", "👋🏽", "\r\n", "z"}
	sample := strings.Join(clusters, "")
	tests := []struct {
		name   string
		cut    func(string, int) string
		length func(string) int
	}{
		{"bytes", PrefixBytes, func(s string) int { return len(s) }},
		{"runes", PrefixRunes, utf8.RuneCountInString},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for limit := range tt.length(sample) + 1 {
				want := ""
				for _, cluster := range clusters {
					if tt.length(want+cluster) > limit {
						break
					}
					want += cluster
				}
				assert.Equal(t, want, tt.cut(sample, limit), "limit %d", limit)
			}
		})
	}
}
