package okf_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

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
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := okf.Parse([]byte(tc.src))
			require.ErrorContains(t, err, tc.problem)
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

func TestFieldMergeAndAliasResolution(t *testing.T) {
	src := "---\na: &a {by: first, at: first}\nb: &b {by: second, at: second}\nmerged: {<<: [*a, *b], by: null}\nquoted: {'<<': *a}\nalias: *a\n---\n"
	doc, err := okf.Parse([]byte(src))
	require.NoError(t, err)
	at := doc.Field("merged", "at")
	require.NotNil(t, at)
	assert.Equal(t, "first", at.Value)
	by := doc.Field("merged", "by")
	require.NotNil(t, by)
	assert.Equal(t, "!!null", by.ShortTag())
	assert.Nil(t, doc.Field("quoted", "by"))
	aliasAt := doc.Field("alias", "at")
	require.NotNil(t, aliasAt)
	assert.Equal(t, "first", aliasAt.Value)

	// Guard against hand-constructed cyclic alias or merge graphs.
	cycleAlias := &yaml.Node{Kind: yaml.AliasNode}
	cycleAlias.Alias = cycleAlias
	cyclic := &okf.Document{
		Metadata: yaml.Node{
			Kind: yaml.MappingNode,
			Tag:  "!!map",
			Content: []*yaml.Node{
				{Kind: yaml.ScalarNode, Tag: "!!str", Value: "loop"},
				cycleAlias,
			},
		},
	}
	assert.Nil(t, cyclic.Field("loop", "x"))

	mergeLoop := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	mergeLoop.Content = []*yaml.Node{
		{Kind: yaml.ScalarNode, Tag: "!!merge", Value: "<<"},
		mergeLoop,
	}
	assert.Nil(t, (&okf.Document{Metadata: *mergeLoop}).Field("missing"))
}
