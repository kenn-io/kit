package sqlmask_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kit/lint/internal/sqlmask"
)

func TestMaskEscapeStrings(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "uppercase escape string with escaped quote",
			src:  `SELECT E'it\'s foo(1, 2)'`,
			want: `SELECT                   `,
		},
		{
			name: "lowercase escape string with doubled quote",
			src:  `SELECT e'it''s \'ok\''`,
			want: `SELECT                `,
		},
		{
			name: "escaped backslash closes string before trailing SQL",
			src:  `SELECT E'\\' || col FROM items`,
			want: `SELECT       || col FROM items`,
		},
		{
			name: "keyword ending in E before plain string is not an escape prefix",
			src:  `SELECT CASE'a' END`,
			want: `SELECT CASE    END`,
		},
		{
			name: "unterminated escape string ending in backslash",
			src:  `SELECT E'abc\`,
			want: `SELECT       `,
		},
		{
			name: "multiline escape string preserves newlines",
			src:  "SELECT E'a\\\nb' FROM t",
			want: "SELECT     \n   FROM t",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := sqlmask.Mask(tc.src, true)
			assert.Len(t, got, len(tc.src))
			assert.Equal(t, tc.want, got)
		})
	}
}
