# MCP tool names

`mcptoolname.Check` checks the names returned by a built server against
Antigravity's `^[a-zA-Z0-9_-]{1,64}$` rule. It returns an error listing every
invalid name.

In an application test, register all tools before checking the server. Enable
optional tools and load every lazy section so the list includes them.

```go
func TestToolNames(t *testing.T) {
    server := buildServer()
    enableOptionalTools(server)
    loadAllSections(server)

    require.NoError(t, mcptoolname.Check(t.Context(), server))
}
```

The setup functions represent the application's own server construction and
tool registration. `Check` lists tools through an in-memory MCP client.
