# Bundled MCP guides

`mcpskills` lets an MCP server teach clients how to use its tools from the
authored Markdown the application already bundles. It serves a fixed catalog;
it does not load paths or execute skills.

```go
catalog, err := mcpskills.New(mcpskills.Config{
    ToolName: "example_skills",
    Guides: []mcpskills.Guide{{
        Entry: mcpskills.Entry{
            Name: "workflow", Title: "Workflow", Summary: "Start here",
        },
        Markdown: bundledWorkflow,
    }},
})
if err != nil {
    return err
}
server := mcp.NewServer(implementation, &mcp.ServerOptions{
    Instructions: existingInstructions + "\n\n" + catalog.Instructions(),
})
catalog.Register(server)
```

Use string constants or `go:embed` for `bundledWorkflow`. If the CLI already
ships the guide, reuse that source. Render any existing application templates at
startup, then append accurate command-to-tool mappings and MCP differences in
the application. Kit does not interpret those mappings or templates.

Call `example_skills {}` to list `{name, title, summary}` entries in authored
order; listing returns both text content and a structured `Output` object with
a `skills` array. Call `example_skills {"name":"workflow"}` to retrieve exact
Markdown as text content with no `structuredContent`, so clients that show
`structuredContent` in place of `content` still show the guide body. Because
guide reads return plain text, `Tool()` leaves `OutputSchema` nil.

When upgrading from an earlier release, update any tool wrapper that requires
`Tool().OutputSchema` to be a non-nil JSON object schema, and any caller or
test that expects `StructuredContent` on named guide reads.

`ToolName` must match `^[a-zA-Z0-9_-]{1,64}$`. Some clients prefix the name
and apply the same 64-character limit to the result: Antigravity calls
`mcp_<server>_<ToolName>`, so keep `ToolName` short enough for that full name to
fit. Before upgrading, rename dotted tool names such as `example.skills` to
`example_skills`. Guide names are
case-sensitive ASCII identifiers matching `[a-z][a-z0-9_-]*`.
The optional `name` must be a nonempty string when present. Null, padded names,
unknown fields, repeated fields, malformed input and unknown names return a
tool result with `isError` set and a message telling the client how to list the
guides, so the model can correct its call. Omitted arguments and `{}` list the
catalog.
Construction rejects duplicate names, empty catalogs, blank text and invalid
UTF-8. Accepted titles, summaries and Markdown retain their exact bytes.

Applications with central tool catalogs can use `catalog.Tool()` and
`catalog.Handler` independently with the SDK's `server.AddTool`. The raw handler
validates its own input, returns text and structured content for listing, and
returns text content alone for named guide reads. Each call
and tool definition owns its mutable result; callers can adapt a returned schema
or tool annotation without changing the catalog.

Append `catalog.Instructions()` before constructing the server; it preserves
caller control over existing instructions. Register the guide tool outside
optional sections to keep it always discoverable. Applications own their
tool names: SDK `AddTool` replaces an existing tool with the same name, so choose
or reserve a unique name. Applications own their catalog filters, deferred loading, authentication, authorization, result bounds
and transport. The helper does not bypass that policy or turn guide text into
an action. See the runnable two-consumer example and in-memory protocol tests.
