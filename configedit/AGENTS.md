# TOML edits

- Keep file access, locking, and schema validation in callers.
- Compare the decoded result with the requested settings before returning bytes.
- Preserve unrelated lines and comments, including disabled entries.
