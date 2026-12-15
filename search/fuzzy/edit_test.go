package fuzzy

import (
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/assert"
)

func TestOneEdit(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"", "", false},
		{"alice", "alice", false},
		{"", "界", true},
		{"", "界界", false},
		{"a", "b", true},
		{"alice", "blice", true},
		{"alice", "allice", true},
		{"alice", "alcie", true},
		{"aaaa", "aaa", true},
		{"aab", "aba", true},
		{"école", "êcole", true},
		{"界éab", "界aéb", true},
		{"a🙂", "a", true},
		{"e\u0301", "é", false},
		{"a\uFFFD", "a", true},
		{"a\uFFFD", "b", false},
		{"\xff", "a", false},
		{"alice", "axixe", false},
		{"abc", "cba", false},
		{"abcd", "badc", false},
	} {
		assert.Equal(t, tc.want, OneEdit(tc.a, tc.b, nil), "%q/%q", tc.a, tc.b)
		assert.Equal(t, tc.want, OneEdit(tc.b, tc.a, nil), "%q/%q", tc.b, tc.a)
	}
}

func TestEditableRunes(t *testing.T) {
	letters := func(r rune) bool { return r >= 'a' && r <= 'z' }
	assert.True(t, OneEdit("abc2", "acb2", letters))
	assert.True(t, OneEdit("ab2", "abc2", letters))
	assert.False(t, OneEdit("ab2", "abx", letters))
	assert.False(t, OneEdit("abx", "ab2", letters))
	assert.False(t, OneEdit("abc", "abé", letters))

	notNumber := func(r rune) bool { return !unicode.IsNumber(r) }
	for _, number := range []string{"2", "٢", "²", "①"} {
		assert.True(t, OneEdit(number+"ab", number+"ba", notNumber))
		assert.True(t, OneEdit("ab", "a"+number+"b", nil))
		assert.False(t, OneEdit("ab", "a"+number+"b", notNumber))
		assert.False(t, OneEdit("a"+number+"b", "ab", notNumber))
		assert.False(t, OneEdit("ab"+number, "ab", notNumber))
		assert.False(t, OneEdit("ab"+number, "abc", notNumber))
		assert.False(t, OneEdit(number+"a", "a"+number, notNumber))
		assert.False(t, OneEdit("a"+number, number+"a", notNumber))
	}
}

func BenchmarkOneEdit(b *testing.B) {
	prefix := strings.Repeat("界", 4096)
	for _, tc := range []struct{ name, left, right string }{
		{"late-swap", prefix + "ab", prefix + "ba"},
		{"two-differences", "a" + prefix + "x", "b" + prefix + "y"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				OneEdit(tc.left, tc.right, nil)
			}
		})
	}
}
