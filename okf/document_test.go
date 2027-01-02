package okf_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/okf"
)

func TestParseInvalid(t *testing.T) {
	for _, tc := range []struct{ name, src, problem string }{
		{"empty file", "", "missing opening"},
		{"body only", "# Heading\n", "missing opening"},
		{"leading blank", "\n---\ntype: Page\n---\n", "missing opening"},
		{"unterminated", "---\ntitle: Page\n", "missing closing"},
		{"empty mapping", "---\n---\n", "must be a YAML mapping"},
		{"sequence", "---\n- page\n---\n", "must be a YAML mapping"},
		{"invalid YAML", "---\ntitle: [\n---\n", "invalid frontmatter YAML"},
		{"duplicate key", "---\ntitle: A page\ntitle: Another\n---\n", "already defined"},
		{"nested duplicate", "---\ngenerated: {by: a, by: b}\n---\n", "already defined"},
		{"second document", "---\ntitle: Page\n...\nother: value\n---\n", "single YAML mapping"},
		{"non-scalar key with merge", "---\n<<: {}\n[a]: b\n---\n", "invalid frontmatter YAML"},
		{"aliased duplicate keys", "---\na: &x {k: 1, k: 2}\nb: [*x, *x, *x, *x]\n---\n", "already defined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := okf.Parse([]byte(tc.src))
			require.ErrorContains(t, err, tc.problem)
			if tc.name == "aliased duplicate keys" {
				assert.Equal(t, 1, strings.Count(err.Error(), "already defined"))
			}
		})
	}
}

func TestEditMetadata(t *testing.T) {
	const body = "# Body\r\n---\n"
	doc, err := okf.Parse([]byte("---\r\ntype: Custom\r\ntitle: First\r\nx-info: {by: editor}\r\n---\r\n" + body))
	require.NoError(t, err)
	doc.Field("title").Value = "Revised"
	data, err := doc.Marshal()
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(data, []byte("---\r\n")))
	updated, err := okf.Parse(data)
	require.NoError(t, err)
	assert.Equal(t, "Revised", updated.Field("title").Value)
	assert.Equal(t, "editor", updated.Field("x-info", "by").Value)
	assert.Nil(t, updated.Field("missing", "key"))
	assert.Equal(t, body, string(updated.Body))
}

func TestMarshalKeepsCommentsAndByteOrderMark(t *testing.T) {
	const page = "\ufeff--- \n# Owner: docs team\n\n# About the type\ntype: Guide\n\n# Last note\n---\n# Body\n"
	doc, err := okf.Parse([]byte(page))
	require.NoError(t, err)
	for range 2 { // A second edit must not lose them either.
		doc.Field("type").Value = "Reference"
		data, err := doc.Marshal()
		require.NoError(t, err)
		text := string(data)
		assert.True(t, strings.HasPrefix(text, "\ufeff---\n"), text)
		for _, comment := range []string{"# Owner: docs team", "# About the type", "# Last note"} {
			assert.Equal(t, 1, strings.Count(text, comment), text)
		}
		assert.True(t, strings.HasSuffix(text, "---\n# Body\n"), text)
		doc, err = okf.Parse(data)
		require.NoError(t, err)
	}
}

func TestMarshalPreservesEmojiEmptyFlowValuesAndTimes(t *testing.T) {
	const page = "---\ntitle: Launch 🚀\nstatus: draft\nflags: {draft}\nschedule: [1:30, 2026-01-02T03:04:05Z]\n---\n# Body\n"
	doc, err := okf.Parse([]byte(page))
	require.NoError(t, err)

	doc.Field("status").Value = "published"
	data, err := doc.Marshal()
	require.NoError(t, err)
	text := string(data)

	assert.Contains(t, text, "title: Launch 🚀\n")
	assert.NotContains(t, text, `\U0001F680`)
	assert.Contains(t, text, "flags: {draft: null}\n")
	assert.Contains(t, text, "schedule: [1:30, 2026-01-02T03:04:05Z]\n")

	reparsed, err := okf.Parse(data)
	require.NoError(t, err)
	assert.Equal(t, "Launch 🚀", reparsed.Field("title").Value)
	assert.Equal(t, "published", reparsed.Field("status").Value)
	assert.Equal(t, "!!null", reparsed.Field("flags", "draft").ShortTag())
	var schedule []any
	require.NoError(t, reparsed.Field("schedule").Decode(&schedule))
	require.Len(t, schedule, 2)
	assert.Equal(t, "1:30", schedule[0])
	assert.Equal(t, time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC), schedule[1])
}
