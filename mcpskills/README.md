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

Use constants or `go:embed` for the guides. If `Markdown` has no frontmatter,
kit writes `name` and `description` from `Name` and `Summary`. Otherwise kit
serves the authored bytes unchanged, and the frontmatter must match those
fields. `Title` becomes the resource's display title. Clients discover
and load guides using `skills/list` and `skills/get`, then read
`skill://<app>/<name>/SKILL.md` as a resource.
The SDK orders `skills/list` by URI; only `Entries()` retains authored order.

App identifiers are nonempty URI hosts without slashes, user information or
ports; for example, `Alpha` and `alpha_beta` are valid. Guide names follow the
SDK's rule: 1 to 64 lowercase Unicode letters, numbers, or non-consecutive
hyphens, with no leading or trailing hyphen. `New` checks name length and limits
summaries to 1024 characters. It rejects empty catalogs, duplicate names,
blank or invalid UTF-8 text, and conflicting frontmatter. A lone
thematic break or an unclosed `---` at the start is accepted as body text. The
catalog snapshots its inputs.

When migrating, remove the custom skills tool and its instructions line, and
rename guide names containing underscores. The application owns authentication,
authorization and transport.
