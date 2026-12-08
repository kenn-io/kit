package mcpskills_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/mcpskills"
)

func fixture() mcpskills.Config {
	return mcpskills.Config{App: "alpha", Guides: []mcpskills.Guide{
		{Name: "workflow", Title: "Workflow", Summary: "Start here", Markdown: "# Workflow\n\nAuthored text.\n"},
		{Name: "search", Title: "Search", Summary: "Find things", Markdown: "# Search\n"},
	}}
}

func TestNewRejects(t *testing.T) {
	cases := map[string]func(*mcpskills.Config){
		"empty app": func(c *mcpskills.Config) { c.App = "" }, "uppercase app": func(c *mcpskills.Config) { c.App = "Alpha" }, "underscore app": func(c *mcpskills.Config) { c.App = "a_b" },
		"no guides":       func(c *mcpskills.Config) { c.Guides = nil },
		"underscore name": func(c *mcpskills.Config) { c.Guides[0].Name = "bad_name" },
		"blank summary":   func(c *mcpskills.Config) { c.Guides[0].Summary = " " },
		"blank title":     func(c *mcpskills.Config) { c.Guides[0].Title = " " }, "invalid title": func(c *mcpskills.Config) { c.Guides[0].Title = "\xff" },
		"invalid summary": func(c *mcpskills.Config) { c.Guides[0].Summary = "\xff" }, "blank markdown": func(c *mcpskills.Config) { c.Guides[0].Markdown = " " }, "invalid markdown": func(c *mcpskills.Config) { c.Guides[0].Markdown = "\xff" },
		"frontmatter":  func(c *mcpskills.Config) { c.Guides[0].Markdown = "---\nname: other\n---\n# Hi\n" },
		"long name":    func(c *mcpskills.Config) { c.Guides[0].Name = strings.Repeat("a", 65) },
		"long summary": func(c *mcpskills.Config) { c.Guides[0].Summary = strings.Repeat("é", 1025) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c := fixture()
			mutate(&c)
			catalog, err := mcpskills.New(c)
			require.Error(t, err)
			assert.Nil(t, catalog)
			assert.NotContains(t, err.Error(), "Authored text")
			if name == "frontmatter" {
				assert.EqualError(t, err, `guide "workflow" Markdown must not include its own frontmatter`)
			}
		})
	}
}

func TestNewRejectsDuplicate(t *testing.T) {
	cfg := fixture()
	cfg.Guides[1].Name = cfg.Guides[0].Name
	catalog, err := mcpskills.New(cfg)
	require.EqualError(t, err, `duplicate guide name "workflow"`)
	assert.Nil(t, catalog)
}

func TestNewAcceptsOpeningRule(t *testing.T) {
	for _, body := range []string{"---\n\n# Guide\n", "---\n\nIntro\n\n---\n", "---\ninvalid"} {
		cfg := fixture()
		cfg.Guides[0].Markdown = body
		_, err := mcpskills.New(cfg)
		require.NoError(t, err)
	}
}

func TestNewAcceptsSDKNames(t *testing.T) {
	for _, name := range []string{"123", "café", strings.Repeat("a", 64)} {
		t.Run(name, func(t *testing.T) {
			cfg := fixture()
			cfg.Guides[0].Name = name
			_, err := mcpskills.New(cfg)
			require.NoError(t, err)
		})
	}
}
