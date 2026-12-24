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

var declaredCases = []struct{ label, raw, name, want string }{
	{"Windows-1251", "\xcf\xf0\xe8\xe2\xe5\xf2", "windows-1251", "Привет"},
	{"iso-8859-7", "\xc3\xe5\xe9\xe1", "iso-8859-7", "Γεια"},
	{"cp1250", "\xc8esk\xfd", "windows-1250", "Český"},
	{"Shift_JIS", "\x93\xfa\x96\x7b", "shift_jis", "日本"},
	{"iso-8859-1", "caf\xe9", "windows-1252", "café"},
	{"shift-jis", "\x93", "shift_jis", "�"},
	{"cp850", "\x82", "ibm850", "é"},
	{"cp932", "\x93\xfa", "shift_jis", "日"},
	{"cp936", "\xd6\xd0", "gbk", "中"},
	{"UTF-16", "\xfe\xff\x00A", "utf-16", "A"},
	{"utf-16", "A\x00", "utf-16", "A"},
	{"csUTF16", "A\x00", "utf-16", "A"},
	{"", "\ufeffA", "utf-8", "\ufeffA"},
	{"utf8mb4", "é", "utf-8", "é"},
	{"hz-gb-2312", "~{VP~}", "hz-gb-2312", "中"},
	{"cp-850", "\x82", "ibm850", "é"},
	{"iso8859_7", "\xc3", "iso-8859-7", "Γ"},
	{"8859-7", "\xc3", "iso-8859-7", "Γ"},
	{"8859_7", "\xc3", "iso-8859-7", "Γ"},
}

func TestDeclared(t *testing.T) {
	for _, tc := range declaredCases {
		t.Run(tc.label, func(t *testing.T) {
			r, name, err := NewReader(iotest.OneByteReader(strings.NewReader(tc.raw)), tc.label, false)
			require.NoError(t, err)
			assert.Equal(t, tc.name, name)
			data, err := io.ReadAll(r)
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(data))
		})
	}
}

func TestUTF16Mark(t *testing.T) {
	for _, tc := range []struct{ raw, name string }{
		{"\xff\xfeA\x00", "utf-16le"},
		{"\xfe\xff\x00A", "utf-16be"},
	} {
		for _, html := range []bool{false, true} {
			r, name, err := NewReader(iotest.OneByteReader(strings.NewReader(tc.raw)), "unknown", html)
			require.NoError(t, err)
			assert.Equal(t, tc.name, name)
			data, err := io.ReadAll(r)
			require.NoError(t, err)
			assert.Equal(t, "A", string(data))
		}
	}
}

func TestRecovery(t *testing.T) {
	for _, tc := range []struct{ label, name string }{
		{"", ""}, {"unknown", ""}, {"utf8", "utf-8"}, {"ANSI_X3.4-1968", "us-ascii"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			src := iotest.OneByteReader(strings.NewReader("日本\x93café\x94\x81\xe9"))
			r, name, err := NewReader(src, tc.label, false)
			require.NoError(t, err)
			assert.Equal(t, tc.name, name)
			data, err := io.ReadAll(r)
			require.NoError(t, err)
			assert.True(t, utf8.Valid(data))
			assert.Equal(t, "日本“café”�é", string(data))
		})
	}
}

func TestHTML(t *testing.T) {
	const meta = "<meta charset=windows-1251>"
	for _, tc := range []struct{ label, head, name, want string }{
		{"", meta, "windows-1251", "П"},
		{"", "\ufeff" + meta, "utf-8", "Ï"},
		{"", "<meta charset=utf-16>", "utf-8", "Ï"},
		{"unknown", `<META content="text/html; charset=windows-1251" http-equiv="Content-Type"/>`, "windows-1251", "П"},
		{"", `<meta http-equiv="Content-Type" content='charset=" windows-1251 "'>`, "windows-1251", "П"},
		{"", `<meta http-equiv="Content-Type" content="charset='windows-1252;unknown'">`, "", "Ï"},
		{"", `<meta http-equiv="Content-Type" content='text/html; name="report; charset=windows-1251"; charset=utf-8'>`, "utf-8", "Ï"},
		{"", `<meta http-equiv="Content-Type" content="text/html; name='report; charset=windows-1251'; charset=utf-8">`, "utf-8", "Ï"},
		{"", `<meta http-equiv="Content-Type" content="text/html; name='report; charset=windows-1251'">`, "", "Ï"},
		{"", `<meta http-equiv="Content-Type" content='text/html; name="a\"; charset=windows-1251"; charset=utf-8'>`, "utf-8", "Ï"},
		{"", `<meta http-equiv="Content-Type" content="text/html; name=O'Brien; charset=utf-8">`, "utf-8", "Ï"},
		{"windows-1252", meta, "windows-1252", "Ï"},
		{"utf-8", meta, "utf-8", "Ï"},
		{"", "<!--" + meta + "-->é", "", "Ï"},
		{"", strings.Repeat(" ", 1024) + meta, "", "Ï"},
	} {
		r, name, err := NewReader(strings.NewReader(tc.head+"\xcf"), tc.label, true)
		require.NoError(t, err)
		assert.Equal(t, tc.name, name)
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, tc.head+tc.want, string(data))
	}
}

func TestStreaming(t *testing.T) {
	src := bytes.NewBufferString(strings.Repeat("é", 10000))
	r, _, err := NewReader(src, "", true)
	require.NoError(t, err)
	assert.Equal(t, 20000-1024, src.Len())
	data, err := io.ReadAll(io.LimitReader(r, 4))
	require.NoError(t, err)
	assert.Equal(t, "éé", string(data))
	assert.Positive(t, src.Len())
}

func TestReplacementLabels(t *testing.T) {
	for _, label := range []string{"iso-2022-kr", "iso-2022-cn", "utf-7"} {
		r, name, err := NewReader(strings.NewReader("café"), label, false)
		require.NoError(t, err)
		assert.Empty(t, name, label)
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, "café", string(data), label)
	}
}

func TestMetaContent(t *testing.T) {
	for _, content := range []string{"text/html; charset='windows-1251'", "charset=windows-1251", "text/html;; charset=windows-1251", "text/html; x-charset=windows-1252; charset=windows-1251"} {
		head := `<meta http-equiv="Content-Type" content="` + content + `">`
		r, _, err := NewReader(strings.NewReader(head+"\xcf"), "iso-2022-kr", true)
		require.NoError(t, err)
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, head+"П", string(data))
	}
}

func TestMetaAttributePrecedence(t *testing.T) {
	for _, head := range []string{
		`<meta charset="windows-1251" CHARSET="utf-8">`,
		`<meta http-equiv="Content-Type" http-equiv="refresh" content="charset=windows-1251">`,
		`<meta http-equiv="Content-Type" content="charset=windows-1251" content="charset=utf-8">`,
	} {
		r, _, err := NewReader(strings.NewReader(head+"\xcf"), "", true)
		require.NoError(t, err)
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, head+"П", string(data))
	}
}
