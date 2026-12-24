package textdecode

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeclared(t *testing.T) {
	for _, tc := range []struct{ label, raw, want string }{
		{"Windows-1251", "\xcf\xf0\xe8\xe2\xe5\xf2", "Привет"},
		{"iso-8859-7", "\xc3\xe5\xe9\xe1", "Γεια"},
		{"cp1250", "\xc8esk\xfd", "Český"},
		{"Shift_JIS", "\x93\xfa\x96\x7b", "日本"},
		{"latin-1", "caf\xe9", "café"},
		{"shift-jis", "\x93", "�"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			r, err := NewReader(t.Context(), iotest.OneByteReader(strings.NewReader(tc.raw)), tc.label, false)
			require.NoError(t, err)
			assert.NotEmpty(t, r.Charset)
			data, err := io.ReadAll(r)
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(data))
		})
	}
}

func TestRecovery(t *testing.T) {
	for _, tc := range []struct{ label, name string }{
		{"", ""}, {"unknown", ""}, {"utf8", "utf-8"}, {"ANSI_X3.4-1968", "us-ascii"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			src := iotest.OneByteReader(strings.NewReader("日本\x93café\x94\x81\xe9"))
			r, err := NewReader(t.Context(), src, tc.label, false)
			require.NoError(t, err)
			assert.Equal(t, tc.name, r.Charset)
			data, err := io.ReadAll(r)
			require.NoError(t, err)
			assert.True(t, r.Invalid)
			assert.True(t, utf8.Valid(data))
			assert.Equal(t, "日本“café”�é", string(data))
		})
	}
}

func TestHTML(t *testing.T) {
	const meta = "<meta charset=windows-1251>"
	for _, tc := range []struct{ label, head, name, want string }{
		{"", meta, "windows-1251", "П"},
		{"unknown", `<META content="text/html; charset=windows-1251" http-equiv="Content-Type"/>`, "windows-1251", "П"},
		{"windows-1252", meta, "windows-1252", "Ï"},
		{"utf-8", meta, "utf-8", "Ï"},
		{"", "<!--" + meta + "-->é", "", "Ï"},
		{"", strings.Repeat(" ", 1024) + meta, "", "Ï"},
	} {
		r, err := NewReader(t.Context(), strings.NewReader(tc.head+"\xcf"), tc.label, true)
		require.NoError(t, err)
		assert.Equal(t, tc.name, r.Charset)
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, tc.head+tc.want, string(data))
	}
}

func TestStreaming(t *testing.T) {
	src := bytes.NewBufferString(strings.Repeat("é", 10000))
	r, err := NewReader(t.Context(), src, "", true)
	require.NoError(t, err)
	assert.Equal(t, 20000-1024, src.Len())
	data, err := io.ReadAll(io.LimitReader(r, 4))
	require.NoError(t, err)
	assert.Equal(t, "éé", string(data))
	assert.Positive(t, src.Len())
}

func TestByteOrderMark(t *testing.T) {
	for _, raw := range []string{"\xef\xbb\xbfcafé", "\xff\xfec\x00a\x00f\x00\xe9\x00", "\xfe\xff\x00c\x00a\x00f\x00\xe9"} {
		r, err := NewReader(t.Context(), strings.NewReader(raw), "", false)
		require.NoError(t, err)
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, "café", string(data))
	}
}

func TestUTF16ByteOrder(t *testing.T) {
	r, err := NewReader(t.Context(), strings.NewReader("\xfe\xff\x00A"), "UTF-16", false)
	require.NoError(t, err)
	assert.Equal(t, "utf-16be", r.Charset)
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, "A", string(data))
}
