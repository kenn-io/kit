# Bundled MCP guides

`mcpskills` serves an application's bundled Markdown through the MCP Skills
extension. It does not read files or execute guide content.

```go
catalog, err := mcpskills.New(mcpskills.Config{
    App: "example",
    Guides: []mcpskills.Guide{{
        Entry: mcpskills.Entry{Name: "workflow", Title: "Workflow", Summary: "Start here"},
        Markdown: bundledWorkflow,
    }},
})
if err != nil { return err }
server, err := catalog.NewServer(implementation, nil)
if err != nil { return err }
// Add the application's tools to server.
```

Use constants or `go:embed` for the guide bodies. `Markdown` is the body
without its own frontmatter; kit writes `name` and `description` from `Name`
and `Summary`. `Title` becomes the resource's display title. Clients discover
and load guides using `skills/list` and `skills/get`, then read
`skill://<app>/<name>/SKILL.md` as a resource.
The SDK orders `skills/list` by URI; only `Entries()` retains authored order.

App identifiers and guide names start with a lowercase ASCII letter and use
lowercase letters, digits, and single hyphens. Names are at most 64 characters;
summaries are at most 1024 characters. Titles and summaries must be single-line
text without control characters. Empty catalogs, blank text, invalid UTF-8 and
Markdown with its own frontmatter and duplicate names are rejected by `New`.
The SDK checks name and summary length when `NewServer` registers the skills. The catalog snapshots its inputs.

When migrating, remove the custom skills tool and its instructions line, and
rename guide names containing underscores. The application owns authentication,
authorization and transport.
