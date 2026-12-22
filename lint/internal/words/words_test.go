package words

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSplit(t *testing.T) {
	for _, tc := range []struct {
		name          string
		words, digits []string
	}{
		{"", nil, nil},
		{"_", nil, nil},
		{"readTimeout", []string{"read", "timeout"}, []string{"read", "timeout"}},
		{"HTTPTimeout", []string{"http", "timeout"}, []string{"http", "timeout"}},
		{"KENN_BENCH_ROWS", []string{"kenn", "bench", "rows"}, []string{"kenn", "bench", "rows"}},
		{"wait2", []string{"wait2"}, []string{"wait", "2"}},
		{"Load10kRows", []string{"load10k", "rows"}, []string{"load", "10", "k", "rows"}},
	} {
		assert.Equal(t, tc.words, Split(tc.name, false), tc.name)
		assert.Equal(t, tc.digits, Split(tc.name, true), tc.name)
	}
}
