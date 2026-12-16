# secretref invariants

- One configuration value holds a secret or names its source. A string is
  always the literal secret; it is never parsed or expanded. Every other
  source is a field of the table form (`env`, `file`, `credential`). Callers declare a
  single key of type `Ref`. `FromFields` adapts existing sibling keys;
  `FromEnv` adapts NAME/NAME_FILE with presence-based conflicts, no precedence.
- Add a source, such as a secret manager or a credential helper, as a new
  table field. Update `Validate`, `UnmarshalTOML`, `UnmarshalJSON`,
  `MarshalTOML`, and `Resolve` together, with tests. Never give the string
  form a new meaning.
- `Ref` must decode with any TOML library: tagged exported fields and
  `UnmarshalText` cover libraries that decode tables into structs, and
  `UnmarshalTOML` covers decoders that try `UnmarshalText` on tables. Do not
  import a TOML library here.
- A table names exactly one source. More than one, or an unknown field, is an
  error. Field-only TOML decoders need strict mode/undecoded-key checking at
  their boundary: Validate cannot see discarded keys. Validation performs no I/O.
- An unset reference resolves successfully without a secret. A configured
  environment, file, or credential source that is missing, empty, or unreadable is an
  error. Callers decide whether to keep running without the provider.
- Exact-empty literals remain unset; blank literals return a reason. Preserve
  literal/env bytes and file bytes except trailing
  CR/LF. Bound raw files to 64 KiB by a bounded read.
- `Secret` redacts direct formatting, JSON and slog; formatting an unexported
  field containing it can expose the value.
  SourceError.Source may name a selector; Reason never contains selectors or
  secret values. Do not forward raw OS/decoder errors that can expose values.
- Files open through `safefileio.OpenSecretFile`, whose trusted path permits
  controlled links and root-owned mounted files. Never repair permissions or
  block on a FIFO.
- Credentials open by name through `safefileio.OpenCredential`. Never turn a
  `file` path into a credential read or a credential name into a path.
- Write private files atomically with one trailing newline; do not create parents
  or write through a final link. Refuse locations the reader cannot access before
  publishing. `EnsureFile` never replaces an existing entry.
- Keep file paths and generated values out of returned error text.
- Publish the validated staged file in its resolved directory, even if a configured parent link changes.
- The literal secret is also the exported `Value` field, so encoders that
  write struct fields instead of calling `MarshalTOML` still keep it; they
  write `{ value = "..." }`, which every decoder reads back.

- Require an existing trusted parent for writes and apply the read policy to existing files.
- Allow concurrent first ensures to each generate a value. Fail if the resolved
  folder changes during generation; preserve it across publication.
- Report `ErrPublished` when a value is on disk and `ErrStagingLeft` when a
  private temporary file containing the secret remains.
