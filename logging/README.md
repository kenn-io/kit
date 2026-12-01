# logging

Package `logging` centralizes the shared `slog` setup used by kenn-io Go CLIs
and services.

It supports:

- `json`, `text`, and TTY-aware `auto` stderr formatting.
- `gcp` stderr formatting: JSON that Google Cloud Logging parses into
  severity, message, timestamp, source location, and OpenTelemetry trace and
  span fields. It only formats output, so it needs no Google Cloud client or
  credentials. `NewCloudLoggingHandler` builds the same handler directly.
- `debug`, `info`, `warn` / `warning`, and `error` levels.
- Optional environment level override with a caller-supplied env var name.
- Optional JSON file logging with daily paths, size rotation, retained rotated
  files, and stderr/file fanout.
- After opening the day's log, file logging deletes regular files with the
  daily prefix, including numbered rotations, whose UTC date falls outside the
  seven dates ending on the current date. Cleanup errors are reported to stderr,
  file logging continues, and a later `BuildHandler` call retries cleanup. On
  Unix, deletion can succeed while another process still has the file open;
  that process keeps writing to a file that no longer has a pathname. On
  Windows, deleting a file another process has open fails, so the file stays
  until a later cleanup succeeds. An explicit `Path` does not trim files.
- Optional per-run id attributes and a file-only logger for TUI commands.

## Migration Notes

For simple stderr-only logging, replace private level parsing and TTY selection
with `logging.NewLogger`. Pass the existing stderr writer, `Format`, `Level`,
`AddSource`, and any caller-owned `EnvLevelVar`. Leave `File` and `AddRunID`
unset to preserve no-file, no-run-id behavior.

For CLI file logging, map the existing config into `logging.Options` with
`AddRunID: true`, the stderr writer, the configured level, and
`FileOptions{Enabled: true, Dir: logsDir, DailyFilePrefix: appName,
MaxBytes: maxFileBytes, KeepRotated: keepRotated}`. Commands that enter a TUI or
alternate screen should continue to swap to `Result.FileOnlyLogger()` and call
`Result.Close()` during shutdown.
