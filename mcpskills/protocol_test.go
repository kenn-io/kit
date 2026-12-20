package mcpskills_test

import (
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/extensions/skills"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/mcpskills"
	"go.kenn.io/kit/okf"
)

func connect(t *testing.T, c *mcpskills.Catalog, opts *mcp.ServerOptions) *mcp.ClientSession {
	t.Helper()
	server, err := c.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, opts)
	require.NoError(t, err)
	st, ct := mcp.NewInMemoryTransports()
	ss, err := server.Connect(t.Context(), st, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, ss.Close()) })
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	require.NoError(t, skills.AddMethods(client))
	cs, err := client.Connect(t.Context(), ct, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, cs.Close()) })
	return cs
}

func TestProtocol(t *testing.T) {
	config := fixture()
	config.Guides[0].Markdown = " \r\n# Guide café\r\n```json\n{\"x\":1}\n```\n"
	config.Guides[1].Name = "café"
	c, err := mcpskills.New(config)
	require.NoError(t, err)
	caps := &mcp.ServerCapabilities{Extensions: map[string]any{"example/other": map[string]any{}}}
	opts := &mcp.ServerOptions{Capabilities: caps, Instructions: "Use these guides"}
	session := connect(t, c, opts)
	assert.Equal(t, "Use these guides", session.InitializeResult().Instructions)
	assert.Contains(t, session.InitializeResult().Capabilities.Extensions, "example/other")
	assert.Contains(t, session.InitializeResult().Capabilities.Extensions, skills.ExtensionID)
	assert.Same(t, caps, opts.Capabilities)
	assert.NotContains(t, caps.Extensions, skills.ExtensionID)
	assert.Contains(t, caps.Extensions, "example/other")

	entries := make(map[string]*skills.Skill)
	for s, err := range skills.List(t.Context(), session, nil, nil) {
		require.NoError(t, err)
		entries[s.URI] = s
	}
	require.Len(t, entries, 2)
	workflow, ok := entries["skill://alpha/workflow/SKILL.md"]
	require.True(t, ok)
	assert.Equal(t, "workflow", workflow.Frontmatter.Name())
	assert.Equal(t, config.Guides[0].Summary, workflow.Frontmatter.Description())
	cafe, ok := entries["skill://alpha/caf%C3%A9/SKILL.md"]
	require.True(t, ok)
	assert.Equal(t, "café", cafe.Frontmatter.Name())

	resources, err := session.ListResources(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, resources.Resources, 2)
	byURI := make(map[string]*mcp.Resource)
	for _, resource := range resources.Resources {
		byURI[resource.URI] = resource
	}
	for i, guide := range config.Guides {
		uri := []string{"skill://alpha/workflow/SKILL.md", "skill://alpha/caf%C3%A9/SKILL.md"}[i]
		got, err := skills.Get(t.Context(), session, &skills.GetSkillParams{URI: uri})
		require.NoError(t, err)
		assert.Equal(t, uri, got.Skill.URI)
		assert.Equal(t, guide.Name, got.Skill.Frontmatter.Name())
		content, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: uri})
		require.NoError(t, err)
		require.Len(t, content.Contents, 1)
		text := content.Contents[0].Text
		assert.True(t, strings.HasSuffix(text, guide.Markdown))
		require.NoError(t, skills.VerifySkillMD(got.Skill, []byte(text)))
		doc, err := okf.Parse([]byte(text))
		require.NoError(t, err)
		require.NotNil(t, doc.Field("name"))
		assert.Equal(t, guide.Name, doc.Field("name").Value)
		resource, ok := byURI[uri]
		require.True(t, ok)
		assert.Equal(t, guide.Title, resource.Title)
		assert.EqualValues(t, len(text), resource.Size)
		manifest, static := got.Skill.Resources.List()
		require.True(t, static)
		require.Len(t, manifest, 1)
		assert.EqualValues(t, len(text), manifest[0].Size)
	}
	tools, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	assert.Empty(t, tools.Tools)

	config.App = "beta"
	other, err := mcpskills.New(config)
	require.NoError(t, err)
	otherSession := connect(t, other, nil)
	got, err := skills.Get(t.Context(), otherSession, &skills.GetSkillParams{URI: "skill://beta/workflow/SKILL.md"})
	require.NoError(t, err)
	assert.Equal(t, "skill://beta/workflow/SKILL.md", got.Skill.URI)
}

func TestFrontmatter(t *testing.T) {
	for _, summary := range []string{"colon: value", "a # comment", "a \"quote\"", "null", "- leading", "2026-01-01", " padded ", "a\x00b", "a\x7fb", "a\u2028b", "Start here\nand continue"} {
		t.Run(summary, func(t *testing.T) {
			cfg := fixture()
			cfg.Guides[0].Summary = summary
			_, err := mcpskills.New(cfg)
			require.NoError(t, err)
		})
	}
	cfg := fixture()
	cfg.Guides[0].Title = "First\nsecond"
	_, err := mcpskills.New(cfg)
	require.NoError(t, err)
}

func TestSnapshot(t *testing.T) {
	cfg := fixture()
	c, err := mcpskills.New(cfg)
	require.NoError(t, err)
	cfg.Guides[0].Markdown = "changed"
	cfg.Guides[0].Name = "changed"
	c.Entries()[0].Name = "changed"
	assert.Equal(t, []mcpskills.Entry{fixture().Guides[0].Entry, fixture().Guides[1].Entry}, c.Entries())
	var texts []string
	for range 2 {
		s := connect(t, c, nil)
		r, err := s.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "skill://alpha/workflow/SKILL.md"})
		require.NoError(t, err)
		texts = append(texts, r.Contents[0].Text)
	}
	assert.Equal(t, texts[0], texts[1])
	assert.True(t, strings.HasSuffix(texts[0], fixture().Guides[0].Markdown))
}
