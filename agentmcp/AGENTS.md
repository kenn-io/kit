# Agent MCP Package Invariants

- Keep the `mcp` prefix and `url`, `backend_url`, and `token_path` keys so installed versions can read each other's records. List servers even when their processes can't be checked.
- Claude Code and Codex fingerprints cover only `replacedKeys` (launch
  fields); env and headers merge per key and stay out. Other agents
  fingerprint the whole entry. Changing the keys or the fingerprint encoding
  after release needs a sidecar version bump.
- A manager marker is a `_managedBy` key on the server entry. Ownership never
  depends on a manager writing it; a takeover removes it.
- Adoption runs only when the name has no record, so a manager's matching
  unmarked entry is indistinguishable from kit's. Recording it needs a
  writable sidecar directory. An app that changes launch fields in its first
  release on this kit needs `--replace` once.
- For fresh installs and owned updates Install records the ownership
  fingerprints before the config write and rolls back if the write fails
  unpublished; takeovers record nothing before it. After it, the new one stands
  alone. Check and PlanInstall never write the sidecar, and applications should
  have version control ignore a workspace config's sidecar. Callers serialize
  mutations of the same config path.
- Non-credential config writes, sidecars, and newly created parent directories
  preserve Unix ownership (`atomicfile.WithPreserveOwner()` and
  `configfile.MkdirAllPreserveOwner`) so privileged runs do not leave
  root-owned files in user home directories. Literal-credential configs keep
  `atomicfile.WithPrivate()`. `InstallOptions.AllowInPlaceOnBusy` opts into
  overwriting an existing regular config file in place only when atomic
  replacement fails unpublished with `EBUSY`, and still validates private
  current-user permissions before modifying a literal-credential config.
