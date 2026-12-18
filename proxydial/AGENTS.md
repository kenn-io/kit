# proxydial invariants

- The command is trusted local configuration. Never derive the executable
  from a destination, evaluate a command string, or fall back to a direct
  connection when a configured helper fails.
- One helper owns one connection. The dial context ends at handoff, not
  at connection close. Closing a connection must unblock I/O and reap
  the helper. Keep deadlines working on Windows as well as Unix.
- Keep helper diagnostics bounded and out of normal error text. Credentials,
  target selection, redirect restrictions, and TLS policy belong to callers.
