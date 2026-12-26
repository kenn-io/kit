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
		"empty app": func(c *mcpskills.Config) { c.App = "" }, "slash in app": func(c *mcpskills.Config) { c.App = "alpha/beta" },
		"app userinfo": func(c *mcpskills.Config) { c.App = "user@alpha" }, "app port": func(c *mcpskills.Config) { c.App = "alpha:123" },
		"app query": func(c *mcpskills.Config) { c.App = "alpha?query" }, "app fragment": func(c *mcpskills.Config) { c.App = "alpha#fragment" },
		"no guides":     func(c *mcpskills.Config) { c.Guides = nil },
		"blank summary": func(c *mcpskills.Config) { c.Guides[0].Summary = " " },
		"blank title":   func(c *mcpskills.Config) { c.Guides[0].Title = " " }, "invalid title": func(c *mcpskills.Config) { c.Guides[0].Title = "\xff" },
		"invalid summary": func(c *mcpskills.Config) { c.Guides[0].Summary = "\xff" }, "blank markdown": func(c *mcpskills.Config) { c.Guides[0].Markdown = " " }, "invalid markdown": func(c *mcpskills.Config) { c.Guides[0].Markdown = "\xff" },
		"frontmatter":  func(c *mcpskills.Config) { c.Guides[0].Markdown = "---\nname: other\n---\n# Hi\n" },
		"long summary": func(c *mcpskills.Config) { c.Guides[0].Summary = strings.Repeat("é", 1025) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c := fixture()
			mutate(&c)
			catalog, err := mcpskills.New(c)
			require.Error(t, err)
			assert.Nil(t, catalog)
			if name == "frontmatter" {
				assert.ErrorContains(t, err, "frontmatter does not match the skill entry")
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
	for _, body := range []string{"---\n\n# Guide\n", "---\n\nIntro\n\n---\n"} {
		cfg := fixture()
		cfg.Guides[0].Markdown = body
		_, err := mcpskills.New(cfg)
		require.NoError(t, err)
	}
}

func TestNewSDKNames(t *testing.T) {
	cases := []struct {
		name  string
		valid bool
	}{
		{"123", true},
		{"café", true},
		{strings.Repeat("a", 64), true},
		{"bad_name", false},
		{"bad/name", false},
		{strings.Repeat("a", 65), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fixture()
			cfg.Guides[0].Name = tc.name
			_, err := mcpskills.New(cfg)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}
