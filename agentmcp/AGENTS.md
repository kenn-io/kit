# Agent MCP Package Invariants

- A same-named server is owned when it declares no manager and its fingerprint
  is recorded, or, with no record, it matches a current registration's
  fingerprint (including the previous bearer registration). Otherwise it is
  foreign and requires `ReplaceForeign`; Check reports foreign without probing.
- Claude Code and Codex fingerprints cover launch keys `command`, `args`,
  `url`, `type`, and `bearer_token_env_var`. Env and headers are excluded:
  same-transport updates merge their keys, supplied values overriding matches.
  Claude represents bearer variables in headers, so those are excluded too.
  Other agents replace and fingerprint the whole entry. Changing fingerprint
  encoding after release requires a sidecar version bump.
- A manager marker is a `_managedBy` key or, in Codex TOML, a
  `# managed by <manager>[: <entry>]` comment above or trailing the server's
  table header. Kit defines these forms; ownership never depends on a manager
  writing them. A takeover removes them.
- An unmarked entry matching the registration fingerprint is adopted, so a
  manager's matching entry cannot be told apart from kit's. Adoption writes the
  sidecar, so it needs a writable sidecar directory.
  When an app changes launch fields in the same release as its first kit
  upgrade, the earlier entry has no record and no match; it needs `--replace` once.
- For owned updates Install records old and new fingerprints before the config
  write; fresh installs and takeovers record only after the config write; a steady-state install writes nothing. Check and
  PlanInstall never write the sidecar. Applications should have version
  control ignore the sidecar beside a workspace config. Callers serialize
  mutations of the same config path.
