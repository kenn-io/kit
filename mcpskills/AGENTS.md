# MCP skills invariants

- Serve only the authored guides supplied to `New`; never read runtime
  skill directories, accept paths, or execute guides.
- The SDK orders `skills/list` by URI; authored order is kept only by `Entries()`.
- Preserve authored frontmatter and bytes when present; otherwise generate
  frontmatter. The manifest digest covers the exact bytes served.
- Keep the app a single serializable URI host and escape guide names in paths.
- New uses SDK validation for skill names, descriptions and URIs; do not
  add a fallback tool.
- Authentication, authorization and transport belong to the application.
