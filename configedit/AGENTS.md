# TOML edits

- Keep file access, locking, and schema validation in callers.
- Before returning edited bytes, decode them and check that every setting has
  the requested value.
- Preserve unrelated lines and comments, including commented-out entries.
