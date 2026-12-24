package textdecode

import (
	"bytes"
	"context"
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

func TestCharsetAliases(t *testing.T) {
	for _, tc := range []struct{ label, raw, want string }{
		{"cp850", "\x82", "é"},
		{"cp932", "\x93\xfa", "日"},
		{"cp936", "\xd6\xd0", "中"},
		{"unicode", "\xfe\xff\x00A", "A"},
		{"ucs-2", "\xfe\xff\x00A", "A"},
		{"csunicode", "\xfe\xff\x00A", "A"},
	} {
		r, err := NewReader(t.Context(), strings.NewReader(tc.raw), tc.label, false)
		require.NoError(t, err)
		assert.NotEmpty(t, r.Charset, tc.label)
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, tc.want, string(data), tc.label)
	}
}

func TestReplacementLabels(t *testing.T) {
	for _, label := range []string{"iso-2022-kr", "iso-2022-cn", "utf-7"} {
		r, err := NewReader(t.Context(), strings.NewReader("café"), label, false)
		require.NoError(t, err)
		assert.Empty(t, r.Charset, label)
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, "café", string(data), label)
	}
}

func TestMetaContent(t *testing.T) {
	for _, content := range []string{"text/html; charset='windows-1251'", "charset=windows-1251", "text/html;; charset=windows-1251"} {
		head := `<meta http-equiv="Content-Type" content="` + content + `">`
		r, err := NewReader(t.Context(), strings.NewReader(head+"\xcf"), "iso-2022-kr", true)
		require.NoError(t, err)
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, head+"П", string(data))
	}
}

func TestCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := NewReader(ctx, strings.NewReader(""), "windows-1251", false)
	require.ErrorIs(t, err, context.Canceled)
}

func TestCanonicalCharset(t *testing.T) {
	for _, tc := range []struct{ label, raw, name, want string }{
		{"csUTF8", "\xef\xbb\xbf\xe9", "utf-8", "é"},
		{"csUTF16LE", "\xff\xfeA\x00", "utf-16le", "A"},
		{"hz-gb-2312", "~{VP~}", "hz-gb-2312", "中"},
		{"cp949", "\xb0\xa1", "euc-kr", "가"},
		{"cp950", "\xa4\xa4", "big5", "中"},
		{"cp874", "\xa1", "windows-874", "ก"},
		{"cp-850", "\x82", "ibm850", "é"},
		{"iso8859_7", "\xc3", "iso-8859-7", "Γ"},
		{"8859-7", "\xc3", "iso-8859-7", "Γ"},
		{"8859_7", "\xc3", "iso-8859-7", "Γ"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			r, err := NewReader(t.Context(), strings.NewReader(tc.raw), tc.label, false)
			require.NoError(t, err)
			assert.Equal(t, tc.name, r.Charset)
			data, err := io.ReadAll(r)
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(data))
		})
	}
}

func TestUnclosedMetaCharset(t *testing.T) {
	head := `<meta http-equiv="Content-Type" content="charset='windows-1251">`
	r, err := NewReader(t.Context(), strings.NewReader(head+"café"), "", true)
	require.NoError(t, err)
	assert.Empty(t, r.Charset)
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, head+"café", string(data))
}

type cancelAfterRead struct {
	cancel context.CancelFunc
	reads  int
}

func (r *cancelAfterRead) Read(p []byte) (int, error) {
	r.reads++
	r.cancel()
	return copy(p, "a"), nil
}

func TestCancelDuringPrefix(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	src := &cancelAfterRead{cancel: cancel}
	_, err := NewReader(ctx, src, "", true)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, src.reads)
}

func TestCancelDuringDecode(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	src := &cancelAfterRead{cancel: cancel}
	r, err := NewReader(ctx, src, "windows-1251", false)
	require.NoError(t, err)
	_, err = io.ReadAll(io.LimitReader(r, 10))
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, src.reads)
}

func TestExplicitLittleEndianAlias(t *testing.T) {
	r, err := NewReader(t.Context(), strings.NewReader("\xfe\xffA\x00"), "csUTF16LE", false)
	require.NoError(t, err)
	assert.Equal(t, "utf-16le", r.Charset)
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, "\ufffeA", string(data))
}

func TestIncompatibleMetaCharset(t *testing.T) {
	const body = "<meta charset=cp037>café"
	r, err := NewReader(t.Context(), strings.NewReader(body), "", true)
	require.NoError(t, err)
	assert.Empty(t, r.Charset)
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, body, string(data))
}

func TestMetaAttributePrecedence(t *testing.T) {
	for _, head := range []string{
		`<meta charset="windows-1251" CHARSET="utf-8">`,
		`<meta http-equiv="Content-Type" http-equiv="refresh" content="charset=windows-1251">`,
		`<meta http-equiv="Content-Type" content="charset=windows-1251" content="charset=utf-8">`,
	} {
		r, err := NewReader(t.Context(), strings.NewReader(head+"\xcf"), "", true)
		require.NoError(t, err)
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, head+"П", string(data))
	}
}

func TestMetaQuotedParameter(t *testing.T) {
	const body = `<meta http-equiv="Content-Type" content='text/html; name="report; charset=windows-1251"; charset=utf-8'>café`
	r, err := NewReader(t.Context(), strings.NewReader(body), "", true)
	require.NoError(t, err)
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, body, string(data))
}
