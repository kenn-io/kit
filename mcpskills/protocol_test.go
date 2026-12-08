package mcpskills_test

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/extensions/skills"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/mcpskills"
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
	for _, app := range []string{"alpha", "beta"} {
		t.Run(app, func(t *testing.T) {
			config := fixture()
			config.App = app
			config.Guides[0].Title = "First\nsecond"
			config.Guides[0].Summary = "Start here\nand continue"
			config.Guides[0].Markdown = " \r\n# Guide café\r\n```json\n{\"x\":1}\n```\n"
			c, err := mcpskills.New(config)
			require.NoError(t, err)
			caps := &mcp.ServerCapabilities{Extensions: map[string]any{"example/other": map[string]any{}}}
			session := connect(t, c, &mcp.ServerOptions{Capabilities: caps, Instructions: "Use these guides"})
			assert.Equal(t, "Use these guides", session.InitializeResult().Instructions)
			assert.Contains(t, session.InitializeResult().Capabilities.Extensions, "example/other")
			assert.NotContains(t, caps.Extensions, skills.ExtensionID)
			assert.Contains(t, session.InitializeResult().Capabilities.Extensions, skills.ExtensionID)
			var entries []*skills.Skill
			for s, err := range skills.List(t.Context(), session, nil, nil) {
				require.NoError(t, err)
				entries = append(entries, s)
			}
			require.Len(t, entries, 2)
			assert.Equal(t, "skill://"+app+"/workflow/SKILL.md", entries[1].URI)
			assert.Equal(t, "skill://"+app+"/search/SKILL.md", entries[0].URI)
			assert.Equal(t, "workflow", entries[1].Frontmatter.Name())
			assert.Equal(t, config.Guides[0].Summary, entries[1].Frontmatter.Description())
			resources, err := session.ListResources(t.Context(), nil)
			require.NoError(t, err)
			require.Len(t, resources.Resources, 2)
			for _, guide := range config.Guides {
				uri := "skill://" + app + "/" + guide.Name + "/SKILL.md"
				got, err := skills.Get(t.Context(), session, &skills.GetSkillParams{URI: uri})
				require.NoError(t, err)
				content, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: got.Skill.URI})
				require.NoError(t, err)
				require.Len(t, content.Contents, 1)
				text := content.Contents[0].Text
				assert.True(t, strings.HasSuffix(text, guide.Markdown))
				require.NoError(t, skills.VerifySkillMD(got.Skill, []byte(text)))
				for _, r := range resources.Resources {
					if r.URI == uri {
						assert.Equal(t, guide.Title, r.Title)
						assert.EqualValues(t, len(text), r.Size)
					}
				}
				manifest, _ := got.Skill.Resources.List()
				require.Len(t, manifest, 1)
				assert.Equal(t, fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(text))), manifest[0].Digest)
				assert.EqualValues(t, len(text), manifest[0].Size)
			}
			tools, err := session.ListTools(t.Context(), nil)
			require.NoError(t, err)
			assert.Empty(t, tools.Tools)
			_, err = skills.Get(t.Context(), session, &skills.GetSkillParams{URI: "skill://" + app + "/missing/SKILL.md"})
			var rpc *jsonrpc.Error
			require.ErrorAs(t, err, &rpc)
			assert.EqualValues(t, jsonrpc.CodeInvalidParams, rpc.Code)
		})
	}
}

func TestFrontmatter(t *testing.T) {
	for _, summary := range []string{"colon: value", "a # comment", "a \"quote\"", "null", "- leading", "2026-01-01", " padded ", "a\x00b", "a\x7fb", "a\u2028b"} {
		t.Run(summary, func(t *testing.T) {
			cfg := fixture()
			cfg.Guides[0].Summary = summary
			c, err := mcpskills.New(cfg)
			require.NoError(t, err)
			s := connect(t, c, nil)
			got, err := skills.Get(t.Context(), s, &skills.GetSkillParams{URI: "skill://alpha/workflow/SKILL.md"})
			require.NoError(t, err)
			resource, err := s.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: got.Skill.URI})
			require.NoError(t, err)
			require.NoError(t, skills.VerifySkillMD(got.Skill, []byte(resource.Contents[0].Text)))
			assert.Equal(t, summary, got.Skill.Frontmatter.Description())
		})
	}
}

func TestSnapshot(t *testing.T) {
	cfg := fixture()
	c, err := mcpskills.New(cfg)
	require.NoError(t, err)
	cfg.Guides[0].Markdown = "changed"
	cfg.Guides[0].Name = "changed"
	c.Entries()[0].Name = "changed"
	var texts []string
	for range 2 {
		s := connect(t, c, nil)
		//nolint:staticcheck // Verify preservation of the SDK default.
		assert.NotNil(t, s.InitializeResult().Capabilities.Logging)
		r, err := s.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "skill://alpha/workflow/SKILL.md"})
		require.NoError(t, err)
		texts = append(texts, r.Contents[0].Text)
	}
	assert.Equal(t, texts[0], texts[1])
	assert.True(t, strings.HasSuffix(texts[0], fixture().Guides[0].Markdown))
}

func TestServerPreservesOptions(t *testing.T) {
	c, err := mcpskills.New(fixture())
	require.NoError(t, err)
	caps := &mcp.ServerCapabilities{Extensions: map[string]any{"example/other": "value"}}
	//nolint:staticcheck // Exercise preservation of the SDK's legacy options.
	opts := &mcp.ServerOptions{Capabilities: caps, Instructions: "Guides", HasResources: true, HasTools: true}
	s := connect(t, c, opts)
	assert.True(t, opts.HasResources) //nolint:staticcheck // Verify the caller's option is unchanged.
	assert.True(t, opts.HasTools)     //nolint:staticcheck // Verify the caller's option is unchanged.
	assert.Nil(t, caps.Logging)       //nolint:staticcheck // Verify caller capabilities are unchanged.
	assert.Equal(t, map[string]any{"example/other": "value"}, caps.Extensions)
	assert.Same(t, caps, opts.Capabilities)
	assert.Equal(t, "Guides", s.InitializeResult().Instructions)
	assert.Contains(t, s.InitializeResult().Capabilities.Extensions, "example/other")
	assert.Contains(t, s.InitializeResult().Capabilities.Extensions, skills.ExtensionID)
}

func TestClientWithoutExtension(t *testing.T) {
	c, err := mcpskills.New(fixture())
	require.NoError(t, err)
	server, err := c.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	require.NoError(t, err)
	st, ct := mcp.NewInMemoryTransports()
	ss, err := server.Connect(t.Context(), st, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, ss.Close()) })
	client := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), ct, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, session.Close()) })
	result, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "skill://alpha/workflow/SKILL.md"})
	require.NoError(t, err)
	require.Len(t, result.Contents, 1)
	assert.True(t, strings.HasSuffix(result.Contents[0].Text, fixture().Guides[0].Markdown))
}
