---
type: Guide
title: Secret sources
description: Configure literal, environment, and private-file secrets with secretref.
generated: { by: antigravity/gemini-4-neon-high, at: "2026-12-17T20:22:00Z" }
---

# Secret sources

Use `secretref.Ref` for a new secret setting. A string always means the literal
secret, including strings that look like paths, environment references, or URIs.

```toml
token = "literal-value"
# Or choose one source:
# token = { value = "literal-value" }
# token = { env = "APP_TOKEN" }
# token = { file = "~/.config/example/token" }
# token = { credential = "api-token" }
```

The same string/object forms work in JSON. Set only one nonempty source. An
absent key, empty string, empty table, or `{ value = "" }` is unset. JSON `null`
is also unset. A whitespace-only literal resolves with `Reason` set to
`inline value is empty`; literal bytes, including NUL, are preserved. Blank or
NUL-containing environment, file, and credential values fail when resolved. JSON object keys
match `value`, `env`, `file`, and `credential` case-insensitively, and null fields are unset.
Repeated identical JSON keys retain the standard decoder's last-value behavior;
avoid duplicate keys in configuration.

## Load, then resolve

Decode into `Ref`, call `Validate` during config loading, then resolve when the
secret is needed:

```go
if err := cfg.Token.Validate(); err != nil {
    return err
}
secret, err := cfg.Token.Resolve()
if err != nil {
    return err
}
client.SetToken(secret.Value)
```

Validation performs no source I/O. It rejects conflicting sources. A configured
environment, file, or credential source that is missing, unreadable, blank, or invalid returns
an error; there is no fallback to another source. Callers decide whether an unset
reference is allowed.

TOML decoders that invoke `UnmarshalTOML` reject unknown source fields. A decoder
that fills exported struct fields can silently discard unknown keys before
`Validate` sees them. Enable that decoder's strict mode or reject its undecoded
keys at the configuration boundary. `Validate` cannot recover discarded keys.
`UnmarshalText` preserves the literal; validate after a field-based decode.

## Existing sibling keys and environment settings

Convert existing `token`, `token_file`, and `token_env` settings without inventing
precedence:

```go
ref, err := secretref.FromFields("token", secretref.Fields{
    Value: cfg.Token, File: cfg.TokenFile, Env: cfg.TokenEnv,
})
```

`FromFields` rejects multiple nonempty fields and names the base key.
New configuration formats should use one `Ref` key instead.

For process environment settings, `secretref.FromEnv("APP_TOKEN")` selects
`APP_TOKEN` or `APP_TOKEN_FILE`. Presence matters: both present is a conflict even
if one is empty; neither present yields an unset reference. Empty `APP_TOKEN`
fails at resolution and empty `APP_TOKEN_FILE` fails at selection. No file is
read during selection. Names must have no surrounding whitespace, `=`, or NUL.
`APP_TOKEN_FILE` paths must have no surrounding whitespace.
Direct `Ref{Env: name}` retains its existing trim-on-resolution behavior;
`FromEnv` rejects edge-spaced names so selection and resolution agree.

## File policy

`safefileio.OpenSecretFile(path)` opens and validates the same regular-file
handle returned to its caller. On Unix, `path` must be absolute. It never
repairs permissions. Unix rules:

- The final file belongs to the effective user with mode `0400` or `0600`, or
  belongs to root without group/other write permission. Root-owned files can
  be world-readable, so check who can read mounted credentials.
- Every traversed directory belongs to root or the effective user and denies
  group/other write. A trusted sticky directory is allowed when its child also
  belongs to root or the effective user (and, for non-directory entries, has
  no additional hard links).
- A group-writable parent such as a `0775` `~/.config/app` is refused.
- In a Linux user namespace that hides root, such as a sandboxed systemd user
  service, the folders and links that lead to the effective user's home directory
  may have a hidden owner. The folders must deny group/other write, sticky or not.
  The home directory and everything below it must belong to the user. The home
  directory comes from the account database, never `$HOME`. Secret writes do not
  get this exception.
- Symlinks are allowed only through trusted parents and root/user-owned link
  entries. Every target path is checked too. This supports projected credential
  layouts such as Kubernetes `token -> ..data/token`. Loops and more than 40
  symlink hops fail. Components before `..` are checked before traversal.
- Linux file access ACLs and unverifiable filesystem policies fail closed;
  parent ACL permissions remain constrained by the mode/ACL mask and sticky rule.
  On macOS,
  files cannot have extended ACLs; parents can have deny-only ACLs, but any
  allowing ACL fails closed. Remote filesystems are rejected.

Windows uses the existing current-user file and protected-DACL checks and
rejects final-entry reparse points. Intermediate junctions retain the existing
Windows behavior; this is not a traversal-wide reparse prohibition.
It does not apply Unix root or mode-bit rules. Other
platforms that cannot enforce the policy fail closed. Existing runtime-state
helpers retain their stricter policy; this API is for reading secrets.

`secretref` additionally limits the raw file to **64 KiB** with a bounded read,
so a growing file cannot bypass the limit. It strips all trailing CR and LF
bytes and preserves all other bytes, including spaces and tabs. It rejects blank results and NUL anywhere. A FIFO or other non-regular
file fails without waiting for a writer.

These rules broaden older `secretref` file support to read-only files, trusted
root-owned mounts, and trusted links. They also reject unsafe ancestors, files
over 64 KiB, and NUL-containing file secrets. Relative `Ref.File` paths resolve
from the working directory. Applications adopting this resolver must account for
their previous limits and trimming.
Error text for environment and file failures has changed; use `SourceError`
fields instead of matching error strings.

## systemd credentials

In a systemd **user** service, load the credential and name it:

```ini
[Service]
LoadCredential=api-token:%h/.config/example/api-token
```

```toml
token = { credential = "api-token" }
```

The name is the credential ID from the unit, never a path. Use this form in a user
service with sandboxing options such as `ProtectSystem=`. systemd runs such a
service in a user namespace that hides the owner of root-owned directories, so
the file policy above refuses every path outside the user's home directory,
including the credential's own path.

`safefileio.OpenCredential(name)` reads only from
`/run/user/<uid>/credentials/<unit>`, which `$CREDENTIALS_DIRECTORY` must name.
It accepts a hidden owner for `/`, `/run`, and `/run/user`, which must still deny
group and other write. The service user must own everything below them, no entry
can be a symlink, and the file must have mode `0400` or `0600`. It refuses root
and programs that gained privileges on exec. The same 64 KiB limit and
trailing-newline handling apply.

If a hidden owner is not root, that user controls `/run/user`. The kernel does not
tell the service which user it is.

In a system service that runs as root, configure the absolute runtime path:

```ini
[Service]
LoadCredential=api-token:/etc/example/api-token
```

```toml
token = { file = "/run/credentials/example.service/api-token" }
```

Use the actual unit name and credential filename. `Ref` strings and `file` paths
get no shell expansion, `$CREDENTIALS_DIRECTORY` expansion, command execution, or
implicit credential lookup.

## Write secret files

`secretref.WriteFile(path, value)` atomically replaces a file with a private
secret. `secretref.EnsureFile(path, generate)` reads an existing secret or
creates one when the file is absent. The parent directory must exist and pass
the file policy above. Existing files follow the read policy, which accepts a
root-owned `0644` file on Unix.

Concurrent calls to `EnsureFile` can each call `generate`, so the function
should only return a new value. They return the same published secret. If a
write returns an error matching `atomicfile.ErrPublished`, the new value is
already visible; read it before deciding whether to retry. An error matching
`atomicfile.ErrStagingLeft` means a private temporary file holding the secret
remains in the folder. The folder and its ancestors must be safe from
modification and renaming by untrusted users. `EnsureFile` fails if a folder
link moves while `generate` runs. If a link moves during a write, later reads follow the link and may not see the saved file.

## Diagnostics

`Secret` exposes `Value`, `Source`, and `Reason`. Formatting a `Secret` directly
with `%s`, `%q`, `%v`, `%+v`, or `%#v`, JSON marshaling, and `slog` redact the
resolved value. Formatting a struct with an unexported `Secret` field can expose
it because `fmt` cannot call the field's methods. Reflective encoders such as
TOML and YAML can also expose `Value`. Access `Value` explicitly only at the
consumer boundary; logging that string directly will expose it. `Ref` is
serializable configuration and can contain a literal secret, so do not log the
configuration itself.

Resolution failures use `*secretref.SourceError`: `Source` names the configured
path, environment, or credential selector, while `Reason` contains no secret or selector.
Use `errors.As` to choose whether a log should include that source. Validation
conflicts can return other errors. A blank literal returns its diagnostic in
`Secret.Reason`.
