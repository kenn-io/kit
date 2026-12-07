# MCP tool schemas

`mcptoolschema.Check` checks the `inputSchema` and `outputSchema` returned by a
built server so strict MCP clients (such as `@modelcontextprotocol/sdk`) do not
reject the `tools/list` response.

It fails when:

- `inputSchema` or `outputSchema` (when present) is not a JSON object with
  `"type": "object"`,
- `inputSchema.properties` or `outputSchema.properties` (when present) is not a
  JSON object, or
- any direct property schema under `inputSchema.properties.<name>` or
  `outputSchema.properties.<name>` is not a JSON object (for example the JSON
  boolean `true` inferred by the Go SDK from an unrestricted struct field such
  as `any`).

In an application test, register all tools before checking the server. Enable
optional tools and load every lazy section so the list includes them.

```go
func TestToolSchemas(t *testing.T) {
    server := buildServer()
    enableOptionalTools(server)
    loadAllSections(server)

    require.NoError(t, mcptoolschema.Check(t.Context(), server))
}
```

The setup functions represent the application's own server construction and
tool registration. `Check` lists tools through an in-memory MCP client and
returns an error listing every invalid schema.
