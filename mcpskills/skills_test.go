package mcpskills_test

import (
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/mcpskills"
)

func fixture() mcpskills.Config {
	return mcpskills.Config{App: "alpha", Guides: []mcpskills.Guide{
		{mcpskills.Entry{Name: "workflow", Title: "Workflow", Summary: "Start here"}, "# Workflow\n\nAuthored text.\n"},
		{mcpskills.Entry{Name: "search", Title: "Search", Summary: "Find things"}, "# Search\n"},
	}}
}

func TestNewRejects(t *testing.T) {
	cases := map[string]func(*mcpskills.Config){
		"empty app": func(c *mcpskills.Config) { c.App = "" }, "uppercase app": func(c *mcpskills.Config) { c.App = "Alpha" }, "underscore app": func(c *mcpskills.Config) { c.App = "a_b" },
		"no guides":       func(c *mcpskills.Config) { c.Guides = nil },
		"underscore name": func(c *mcpskills.Config) { c.Guides[0].Name = "bad_name" }, "long name": func(c *mcpskills.Config) { c.Guides[0].Name = strings.Repeat("a", 65) },
		"blank summary": func(c *mcpskills.Config) { c.Guides[0].Summary = " " }, "long summary": func(c *mcpskills.Config) { c.Guides[0].Summary = strings.Repeat("é", 1025) },
		"blank title": func(c *mcpskills.Config) { c.Guides[0].Title = " " }, "invalid title": func(c *mcpskills.Config) { c.Guides[0].Title = "\xff" },
		"invalid summary": func(c *mcpskills.Config) { c.Guides[0].Summary = "\xff" }, "blank markdown": func(c *mcpskills.Config) { c.Guides[0].Markdown = " " }, "invalid markdown": func(c *mcpskills.Config) { c.Guides[0].Markdown = "\xff" },
		"frontmatter":            func(c *mcpskills.Config) { c.Guides[0].Markdown = "---\nname: other\n---\n# Hi\n" },
		"malformed frontmatter":  func(c *mcpskills.Config) { c.Guides[0].Markdown = "---\ninvalid" },
		"title newline":          func(c *mcpskills.Config) { c.Guides[0].Title = "first\nsecond" },
		"summary nul":            func(c *mcpskills.Config) { c.Guides[0].Summary = "a\x00b" },
		"summary del":            func(c *mcpskills.Config) { c.Guides[0].Summary = "a\x7fb" },
		"summary line separator": func(c *mcpskills.Config) { c.Guides[0].Summary = "a\u2028b" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c := fixture()
			mutate(&c)
			catalog, err := mcpskills.New(c)
			require.Error(t, err)
			assert.Nil(t, catalog)
			assert.NotContains(t, err.Error(), "Authored text")
			if name == "frontmatter" || name == "malformed frontmatter" {
				assert.EqualError(t, err, `guide "workflow" Markdown must not include its own frontmatter`)
			}
		})
	}
}

func TestNewServerRejectsDuplicate(t *testing.T) {
	cfg := fixture()
	cfg.Guides[1].Name = cfg.Guides[0].Name
	catalog, err := mcpskills.New(cfg)
	require.NoError(t, err)
	_, err = catalog.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	require.Error(t, err)
}
