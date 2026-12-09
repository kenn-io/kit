# Agent MCP Package Invariants

- Claude Code and Codex fingerprints cover only `replacedKeys` (launch
  fields); env and headers merge per key and stay out. Other agents
  fingerprint the whole entry. Changing the keys or the fingerprint encoding
  after release needs a sidecar version bump.
- A manager marker is a `_managedBy` key or, in Codex TOML, a
  `# managed by <manager>[: <entry>]` comment above or trailing the server's
  table header. Kit defines these forms; ownership never depends on a manager
  writing them. A takeover removes them. Comments from fields and child tables
  must stay inside the server section when rewriting it, not above its header.
- Adoption runs only when the name has no record, so a manager's matching
  unmarked entry is indistinguishable from kit's. Recording it needs a
  writable sidecar directory. An app that changes launch fields in its first
  release on this kit needs `--replace` once.
- For owned updates Install records old and new fingerprints before the
  config write and rolls back if the write fails unpublished; fresh installs
  and takeovers record nothing before it. After it, the new one stands alone.
  Check and PlanInstall never write the sidecar, and applications should have
  version control ignore a workspace config's sidecar. Callers serialize
  mutations of the same config path.
