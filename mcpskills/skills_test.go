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
		{mcpskills.Entry{Name: "workflow", Title: "Workflow", Summary: "Start here"}, "# Workflow\n\nAuthored text.\n"},
		{mcpskills.Entry{Name: "search", Title: "Search", Summary: "Find things"}, "# Search\n"},
	}}
}

func TestNewRejects(t *testing.T) {
	cases := map[string]func(*mcpskills.Config){
		"empty app": func(c *mcpskills.Config) { c.App = "" }, "uppercase app": func(c *mcpskills.Config) { c.App = "Alpha" }, "underscore app": func(c *mcpskills.Config) { c.App = "a_b" },
		"no guides": func(c *mcpskills.Config) { c.Guides = nil }, "duplicate": func(c *mcpskills.Config) { c.Guides[1].Name = c.Guides[0].Name },
		"underscore name": func(c *mcpskills.Config) { c.Guides[0].Name = "bad_name" }, "long name": func(c *mcpskills.Config) { c.Guides[0].Name = strings.Repeat("a", 65) },
		"blank summary": func(c *mcpskills.Config) { c.Guides[0].Summary = " " }, "long summary": func(c *mcpskills.Config) { c.Guides[0].Summary = strings.Repeat("é", 1025) },
		"blank title": func(c *mcpskills.Config) { c.Guides[0].Title = " " }, "invalid title": func(c *mcpskills.Config) { c.Guides[0].Title = "\xff" },
		"invalid summary": func(c *mcpskills.Config) { c.Guides[0].Summary = "\xff" }, "blank markdown": func(c *mcpskills.Config) { c.Guides[0].Markdown = " " }, "invalid markdown": func(c *mcpskills.Config) { c.Guides[0].Markdown = "\xff" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c := fixture()
			mutate(&c)
			catalog, err := mcpskills.New(c)
			require.Error(t, err)
			assert.Nil(t, catalog)
			assert.NotContains(t, err.Error(), "Authored text")
		})
	}
}
