# Agent MCP Package Invariants

- A same-named server is the application's when it declares no manager and
  either its fingerprint is recorded for the name in the
  `.<config name>.agentmcp` sidecar beside the config or, with no record, it
  equals a registration the application would write today, user settings
  included (the current one, or the one `PreviousBearerTokenEnvVar` produced).
  Anything else under the name is foreign: install writes nothing and returns
  `ErrForeignServer`, Check reports `foreign` before any probe, and
  `ReplaceForeign` writes the entry whole and records it.
- The fingerprint covers exactly the values an install replaces. For Claude
  Code and Codex, `mergeEntry` replaces the `replacedKeys` (`command`, `args`,
  `url`, `type`, `bearer_token_env_var`, `env`, `headers`, `http_headers`,
  `env_http_headers`) as units and keeps every other key; every other agent's
  entry is replaced whole, so its fingerprint covers the whole entry. A change
  to `replacedKeys` or to the fingerprint encoding needs a sidecar version bump.
- A manager marker is a `_managedBy` key or, in Codex TOML, a
  `# managed by <manager>[: <entry>]` comment above or trailing the server's
  table header. Kit defines these forms; ownership never depends on a manager
  writing them. A takeover removes them.
- An unmarked entry identical to the registration is adopted, so a manager's
  byte-identical entry cannot be told apart from kit's. Adoption writes the
  sidecar, so it needs a writable sidecar directory.
- Install records the old and new fingerprints before the config write and the
  new one alone after it; a steady-state install writes nothing. Check and
  PlanInstall never write the sidecar. Applications should have version
  control ignore the sidecar beside a workspace config. Callers serialize
  mutations of the same config path.
