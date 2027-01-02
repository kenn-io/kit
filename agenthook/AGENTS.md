# Agent Hook Package Invariants

- Before Claude's check runs Apple's git, check that developer tools are selected.
- Claude Code's `disableAllHooks` check mirrors 2.1.353+ precedence: shared
  project `.claude/settings.json` can disable hooks but cannot override
  user-level `disableAllHooks: true`, while `.claude/settings.local.json` (and
  the Unix main-checkout local file) overrides both. Non-boolean values in any
  layer remain an error.
- OpenCode `InstallContext` and `Check` probe `opencode --version` through
  `internal/binaryprobe.Run` (with a 5s timeout) so 1.x is refused before
  writing `plugins/agenthook/tui.js`; `exec.ErrNotFound`, `>= 2`, and `0.0.0-*`
  dev/beta builds are allowed, while other probe failures are surfaced.
  `PlanInstall` stays offline.
- The exported event and tool vocabulary follows Claude Code. Agent-specific
  names belong in profiles; callers should not need native event names to
  describe equivalent hooks.
- Claude Code before 2.1.335 shows a settings warning at start for an
  `Interrupt` hook and skips only that entry.
- Handle must dispatch typed Claude Code inputs after normalizing field, event,
  and tool names. Preserve the complete normalized payload in CommonInput.Raw;
  agent-specific structural promotion belongs here rather than in consumers.
- Handler methods return event-specific output types. Keep NoopHandler complete
  so consumers can embed it and override only the lifecycle events they use.
- Handle owns native response encoding after typed dispatch. A profile must
  translate supported control output into its harness's response schema and
  return an error for unsupported control output; never silently downgrade a
  security decision to observational success. Every profile must explicitly
  select a response format; the zero value is intentionally invalid.
- When an unsupported field accompanies a block, a replaced tool output, or a
  request to end the run, encode those alone instead of failing: several agents go
  ahead after a failed hook. Drop a replacement only
  from an answer that still ends the run. A block without a
  reason gets a default one.
- Refuse a field that an agent ignores. Codex and Muse Code go further and discard
  the whole answer, a block included.
- Handle requires a finite input reader that reaches EOF. Its context governs
  handler execution but cannot interrupt reads from an arbitrary `io.Reader`;
  do not introduce a goroutine-backed reader shim that can leak on cancellation.
- Profiles own config discovery, native event and tool translation, file
  format, response encoding, and profile-specific input requirements. A native
  lifecycle hook that lacks a Claude field leaves the typed field at its zero
  value; it must not weaken validation for profiles whose schema requires that
  field. Add support for a new harness here rather than in each consuming
  application.
- Keep an authoritative upstream documentation or implementation URL beside
  non-obvious native matcher and response mappings so profile behavior can be
  checked without guessing from another agent's vocabulary.
- JSON harnesses use either Claude-style nested handlers or native direct
  entries. Keep those encodings separate, and let each profile own event names,
  timeout units, timeout fields, failure policy, and cross-platform command
  fields. Decision-bearing Cursor registrations are fail-closed because Cursor
  otherwise allows the operation when a hook crashes or emits invalid JSON.
- Droid keeps events at the top level of `hooks.json`, and under `hooks` only in its
  settings files. An event in `hooks.json` turns off the same event in
  `settings.json`, and the file itself turns off the older `hooks/hooks.json`, so
  install copies those hooks in first.
- Script profiles (Pi, OpenCode, omp) own one kit-named module. Edit only its delimited
  registration block, refuse a file without that block, rewrite the runtime
  on every write, delete the module when uninstall removes its last hook, and
  spawn registered argv without a shell on every OS. The runtime stops waiting
  for a command shortly after it exits even when a process it started still
  holds stdout or stderr, and keeps draining both pipes without holding the
  harness open. Response collection is opt-in: retain ordered JSON objects from
  successful commands, treat blank stdout as no response, report failures
  separately, reject invalid UTF-8, cap stdout at 16 MiB, and release captured
  buffers on completion even if a descendant holds a pipe open.
  The Pi module reports only from Pi's interactive terminal (`ctx.mode` is
  `tui`), so print, json, and rpc runs, subagents included, stay silent. It
  needs Pi 0.80.4 or later (`ctx.mode` 0.78.1, `agent_settled` 0.80.4).
  Its tool hooks fail open, as Claude Code's do: Pi blocks a tool whose
  `tool_call` handler throws, so the module catches every hook failure and
  notifies the user instead. Stop runs from `turn_end` once an answer finished
  with no tool results or pending messages, because `ctx.signal` is unset after
  the run ends and Escape could not cancel the hook there. Continuing the run
  needs Pi 0.87.0. `agent_settled` reports Stop only when `turn_end` did not,
  with a 10-second cap. Both use the `agent_settled` registration key, so
  modules installed before tool hooks existed keep their Stop hooks.
  A script profile must run its hook commands from the process the user's
  terminal started, never from a shared server, so each report carries that
  terminal's environment.
  The omp module handles lifecycle callbacks only for TUI main-agent sessions,
  runs `PreToolUse` decisions for every agent kind and mode, and fails closed
  on `PreToolUse` command failure or invalid output. It uses the session
  manager's transcript identity even for Stop, and retires only an announced
  identity upon replacement, preserving the ended session's cwd. It reports
  SessionStart and interactive input submissions including local commands
  immediately, even before a transcript exists;
  validate native outputs and report failures in the TUI. omp aggregates decision
  handlers in registration order. Lifecycle callbacks share a 25-second deadline
  across both replacement phases, reserving half for SessionStart; Stop honors
  cancellation silently, since an interrupt is not a hook failure. Each
  decision command has a 25-second cap (omp defaults to 30 seconds per
  handler). Pi and omp use separate files, and the Pi module stays inert under
  omp; in a shared directory, a Pi module predating its omp guard can duplicate
  SessionStart and UserPromptSubmit until Pi hooks are reinstalled.
  The OpenCode module retires its reported root with SessionEnd as soon as
  its terminal shows a session with another root or that root is deleted,
  and never from cleanup, which also runs on hot reload and reinstall. Setup
  re-sends SessionStart for a tracked root with a record, even on the home route,
  then reports UserPromptSubmit if it's running, or Stop if a previously running
  turn became idle during reload. A missing record sends SessionEnd.
  The plugin sends UserPromptSubmit, without a prompt, when the shown root starts
  running, including a turn already running when the terminal adopts it.
  Working state follows OpenCode's running state; a transition to idle sends
  Stop, including shutdown interrupts.
  Cwd is the TUI's launch directory. Each report comes from one terminal process.
  Several terminals can report the same session_id, so hosts should keep one
  record per terminal rather than one per session ID.
- Keep each harness profile in its own agent-named file (`claude.go`,
  `codex.go`, and so on). `profile.go` owns only the shared vocabulary,
  registry, and lookup behavior.
- A marker is a caller-provided, application-namespaced unique substring that
  identifies application commands. Install and uninstall may replace or remove
  only marker commands the application owns, and must preserve unrelated hooks
  and top-level config. A marker command that declares no other manager is
  owned when its fingerprint (native event, matcher and command text) is
  recorded for the marker in the `.<config name>.agenthook` sidecar beside the
  config or, with no record, is identical to the current registration;
  `ReplaceForeign` owns every marker command. Any other is foreign: install
  writes nothing and returns `ErrForeignHook`, uninstall removes only owned
  commands and returns it, and Check reports `foreign`. Install records the
  old and new commands before the config write and what it wrote after;
  uninstall drops the record after it. Check never writes the sidecar, script
  profiles keep none, and applications should have version control ignore a
  workspace config's sidecar.
- With `AdoptMatchingArguments`, treat an unrecorded marker command as owned when its event, scope, and every command variant's executable file name and argument words match the registration, whatever its directory. In a Windows command variant, ignore case and a command extension (`.exe`, `.cmd`, `.bat`, `.com`); compare POSIX names exactly.
- Ignore `AdoptMatchingArguments` in script profiles.
- Add adopted old commands to the interim record before the config write.
- Claude exec-form hooks store the executable in `command` and its arguments
  in `args`. Install validation and removal must both match the marker against
  `command` and `args` joined by single spaces, while ownership fingerprints
  preserve argv boundaries so distinct argument splits do not collide.
- A profile whose harness refuses to start without certain top-level config
  fields declares them in `newConfigFields`; install seeds them only when it
  creates the config or finds it empty. Muse Code needs `schema_version`, and
  it rejects Claude's exec form, so its Windows commands use `commandWindows`.
- Do not silently enable an agent's hook auto-approval setting. Setup may record
  Codex trust only for hooks it wrote in that run, after a terminal prompt lists
  their commands and gets an explicit yes, or through `agentsetup.ApproveNewCodexHooks` after an app consent screen. Check never writes trust.
- Codex keys a hook's approval and its off switch by group and handler position.
  Replace a removed group with `{"hooks": []}` while later groups follow it, and
  never put another hook there.
- Codex Check reports its validated workspace through setup's internal hook
  callback before returning Missing, even when no hooks are installed.
- Antigravity CLI Check inspects the selected user or workspace hooks file
  without launching the CLI. Match and count only commands owned by the
  marker, and respect the enabled setting of each group containing them.
- JSON and YAML writes must preserve symlinked config paths and existing file
  mode bits. `writeConfig` resolves a symlinked path only to create the
  target's directory, then writes through the original path with
  `atomicfile.WriteFile(..., WithFollowLink())` so a link retargeted before
  commit is refused rather than writing the stale destination. Pass
  `WithFollowLink` only when the first `Lstat` saw a symlink; a config that
  was a regular file or absent keeps atomicfile's default, which refuses a
  link swapped in before the write. Callers must serialize mutations that
  target the same config path.
- When a config write returns an error wrapping `atomicfile.ErrPublished`,
  `Install` and `Uninstall` return the populated `Result` with that error so
  callers know the planned mutation became visible.
