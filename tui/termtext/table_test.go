package termtext

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"text/tabwriter"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteTable(t *testing.T) {
	tests := []struct {
		name string
		rows [][]string
		want string
	}{
		{
			name: "wide values keep columns aligned",
			rows: [][]string{{"日本語", "a"}, {"中文", "b"}, {"👩‍💻", "c"}, {"plain", "d"}},
			want: "日本語  a\n中文    b\n👩‍💻      c\nplain   d\n",
		},
		{
			name: "line breaks and tabs stay in their column",
			rows: [][]string{{"a\nb", "1"}, {"c\r\nd", "2"}, {"e\tf", "3"}, {"longer", "4"}},
			want: "a b     1\nc d     2\ne f     3\nlonger  4\n",
		},
		{
			name: "zero-width value",
			rows: [][]string{{"a", "\u200b", "x"}, {"xx", "xx", "x"}},
			want: "a   \u200b    x\nxx  xx  x\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			require.NoError(t, WriteTable(&out, tt.rows))
			assert.Equal(t, tt.want, out.String())
		})
	}
}

func TestWriteTableMatchesTabwriterForPlainValues(t *testing.T) {
	tests := []struct {
		name string
		rows [][]string
	}{
		{name: "header and numbers", rows: [][]string{{"NAME", "COUNT"}, {"box", "12"}, {"a-longer-name", "3"}}},
		{name: "empty cells", rows: [][]string{{"", "ID", "AGE"}, {"a", "", "2d"}, {"b", "7", ""}}},
		{name: "leading spaces", rows: [][]string{{"  x", "1"}, {"xx", "  2"}}},
		{name: "uneven rows", rows: [][]string{{"a", "b", "c"}, {"a much longer note"}, {}, {"dddd", "e"}}},
		{name: "short row between longer rows", rows: [][]string{
			{"a", "b", "c", "d"},
			{"a much longer value", "b", "c", "d"},
			{"a", "bbbbbbb", "c"},
			{"x", "y"},
			{"dddd", "ee", "f", "g"},
			{"d", "eeeeeeeeee", "ffffff", "g"},
			{"d", "e", "f", "g"},
		}},
		{name: "no rows"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var want strings.Builder
			tw := tabwriter.NewWriter(&want, 0, 0, 2, ' ', 0)
			for _, row := range tt.rows {
				_, err := fmt.Fprintln(tw, strings.Join(row, "\t"))
				require.NoError(t, err)
			}
			require.NoError(t, tw.Flush())

			var out strings.Builder
			require.NoError(t, WriteTable(&out, tt.rows))
			assert.Equal(t, want.String(), out.String())
		})
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestWriteTableReturnsWriteError(t *testing.T) {
	want := errors.New("broken pipe")
	err := WriteTable(failingWriter{err: want}, [][]string{{"a"}})
	assert.ErrorIs(t, err, want)
}
