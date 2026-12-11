# Agent hook commands

For an application with its own hook handler, attach
`agentsetup.NewHookCommand(options)` to its Cobra root. The callback returns
`agenthook.InstallOptions` for one harness: the executable and arguments to
run, the events to register, and a stable application-specific marker. Reject
agents your handler does not support. For `HookUninstall`, return just the
marker and config path; removal then works after the executable is gone for
hooks kit recorded writing. Uninstall also asks for the `HookInstall` options
and, when they resolve, removes unrecorded hooks identical to them; anything
else needs a reinstall or `--replace`. Use the same options with
`agentsetup.Hooks` if your application also has an aggregate setup command.
See the [compiling example](hook_command_test.go).

```console
example agent-hook install --harness claude --dry-run
example agent-hook install --harness claude
example agent-hook status --harness claude
example agent-hook uninstall --harness claude --dry-run
example agent-hook uninstall --harness claude
```

The hook command selects a runtime with `--harness`, leaving any inherited
`--agent` output flag untouched. No command runs at application startup. A bare `agent-hook` shows help.
Installation and removal affect only registrations identified by your marker
that kit wrote; other hooks and harness trust decisions remain the user's. A
marker registration kit did not write, such as one another hook manager owns,
stays in place: install, uninstall and setup name it and fail, and `--replace`
takes it over. A hook installed before this version that differs from the
current registration may need `--replace` once. Kit records the hooks it wrote
in a `.<config name>.agenthook` file beside the config; a project should ignore
the one beside a workspace config such as Antigravity's `.agents/hooks.json`. Dry runs report the
target and whether it would change, without writing files, running the harness,
or printing its config. Serialize mutations of the same config path.

`status` (alias `check`) checks **readiness**, not just presence. As with
aggregate setup, a non-ready result, including unknown, returns
`agentsetup.ErrNotReady`. Kit inspects the active user configuration for Claude
Code and Codex. For Antigravity CLI, it checks the selected user or workspace
hook file and resolves the hook executable. Use `/hooks` in Antigravity to see
which hooks it loaded. Checking Codex may start its app-server, which can
create its own state and install bundled skills.

Aggregate setup detects `claude`, `codex`, and `agy` on `PATH` when `--agent`
is omitted.

To preserve an existing `example agent hook` spelling, change the returned
command's `Use` to `"hook"` and attach it to the application's `agent` group.
Application-specific scope flags belong on the returned command as persistent
flags; resolve them to the appropriate config path in the options callback.
If `status` already lists live sessions, first find the readiness child with
`hook.Find([]string{"status"})`. Set its `Use` to `"check"` and clear its
`Aliases` before attaching the existing session-status command.
Git hooks and managed instruction-file blocks are separate integrations: do
not register command hooks as a substitute for an explicitly hookless setup.

After showing its consent screen, an app can call `ApproveNewCodexHooks` around
installation and read the returned readiness status. Serialize hook config edits
during the call. The check must report the same workspace supplied to the call;
for a `Hooks` item, set `InstallOptions.WorkspaceDir` to that workspace.
The check must run in this process; a subprocess check cannot report, so approval returns an error and the hooks stay for review in `/hooks`.
Use `WithCodexExecutable` on the context when Codex is outside `PATH`; it also selects the executable for MCP checks. If the
check or trust write fails after installation, a retry treats those hooks as
pre-existing; review them in Codex with `/hooks`.
