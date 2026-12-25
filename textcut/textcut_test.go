package textcut

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

func TestPrefixEveryLimit(t *testing.T) {
	assert.Equal(t, "日本語", PrefixBytes("日本語のコマンド", 10))
	assert.Empty(t, PrefixRunes("a", 0)) // catches an early return one byte too wide

	clusters := []string{"a", "\xff", "é", "日", "e\u0301", "👨\u200d👩\u200d👧", "🇯🇵", "👋🏽", "\r\n", "z"}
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
			for limit := -1; limit <= tt.length(sample); limit++ {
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
