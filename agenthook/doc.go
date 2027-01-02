// Package agenthook installs command hooks into supported agent harnesses and
// normalizes their input for Claude Code-style hook handlers.
//
// Public event and matcher names follow Claude Code.
// Agent profiles translate those names to the native config path, events, tools,
// and file format used by each harness. This lets applications describe one set
// of lifecycle hooks while support for new agents stays centralized in kit.
// Profiles are provided for Antigravity CLI (agy), Claude Code, Codex, GitHub
// Copilot CLI, Cursor, Factory Droid, Gemini CLI, Hermes Agent, Muse Code,
// omp, OpenCode, Pi, and Qwen Code. The agy profile maps UserPromptSubmit to
// PreInvocation, which agy runs before every model call in a turn, and has no
// SessionEnd or PostToolUse. For agy's Bash (run_command) tool, Handle copies
// CommandLine to command on input while keeping the original fields, and maps
// PreToolUseOutput.UpdatedInput to overwrite (translating command back to
// CommandLine). Antigravity CLI, Gemini CLI, and Hermes Agent shallow-merge
// UpdatedInput into the original tool arguments rather than replacing the whole
// object as Claude Code does. On Stop, agy sets fullyIdle to false in
// CommonInput.Raw while the main agent waits for subagents. Pi and
// OpenCode have no command-hook config, so their profiles write a kit-owned
// module that runs the registered commands. The Pi module reports only from
// Pi's interactive terminal, so print, json, and rpc runs, subagents included,
// stay silent. Its SessionEnd fires only when another session replaces the
// current one (new, resume, or fork), never on quit or reload. The module
// reports an event only once Pi has saved the session file, so every reported
// ID resumes: a new session's SessionStart and first prompt wait for that save,
// and a --no-session run reports nothing. Pi reports startup when it opens a
// saved session (pi --session or --continue), so the module reports that
// SessionStart with source resume. Its tool hooks can deny a call or add
// context, and a Stop hook can continue the run. Escape cancels a Stop hook.
// A command that fails is shown to the user and does not block the tool. Stop
// needs Pi 0.87.0 to continue a run; earlier versions, and runs that end
// without a finished answer, only report it, for at most 10 seconds.
// A failed command's error ends with the
// tail of its stderr. Uninstall deletes the module once no application's
// hooks remain. A root index.ts, index.js, or package.json pi.extensions in
// Pi's extensions directory stops Pi from loading the module. It needs Pi
// 0.80.4 or later. The OpenCode 2.x TUI plugin reports the root session its
// terminal shows and that session's lifecycle events.
// The omp profile installs extensions/agenthook-omp.js in the selected agent
// directory. Set ConfigPath explicitly when using omp's CLI-only --profile.
// Its main interactive session reports submissions at the input boundary,
// including local commands, and uses the session-manager ID throughout. omp
// sends no input event for a prompt given on its command line, so that prompt
// is not reported. It
// reports SessionStart and input before the transcript is saved.
// SessionEnd reports replacement, not quit. Tool decisions and Stop blocks
// return promptly; failures appear in the TUI and do not override valid sibling
// decisions. Nonblank tool contexts join in registration order. Each
// lifecycle callback has a 25-second deadline; replacement reserves half for
// SessionStart. Each decision command is
// capped at 25 seconds against omp's default 30-second handler timeout; omp
// does not expose a lower custom tool-call timeout to the extension. Stop
// honors cancellation without reporting it as a failure. A current Pi module
// does nothing under omp, so omp sessions report only through this profile; in
// a shared directory, a Pi module predating that guard can duplicate
// SessionStart and UserPromptSubmit until Pi hooks are reinstalled. The omp
// mappings follow omp v19.2.1; session_stop needs v16.1.0.
// Several terminals can report the same session_id, so hosts should keep one
// record per terminal.
//
// Applications identify their hooks with a stable marker embedded in the
// command. Reinstalling keeps a marked hook whose executable moved when its
// active command arguments and other settings match and the installed executable
// resolves, and otherwise writes the requested executable. ReplaceMoved always
// writes the requested executable. Uninstalling removes only marked commands.
// A sidecar beside the config records which marked commands the application
// wrote. Install leaves any other marked command and returns ErrForeignHook
// without writing; Uninstall removes the rest and returns it. Without a
// record, a command identical to the current registration that declares no
// other manager is adopted. ReplaceForeign takes every marked command over.
// Nested JSON reinstalls retain the group and handler positions of existing
// event/matcher registrations. Changed matchers reuse single-handler groups
// in the same event, and new registrations append after existing groups.
// Codex remembers approvals by position, so removing a group there leaves an
// empty one while later groups follow it, and new groups still append. A handler
// removed from a group that it shares renumbers the handlers after it.
//
// For example, install an application's Hermes hooks with a stable marker:
//
//	result, err := agenthook.Install(agenthook.AgentHermes, agenthook.InstallOptions{
//		Executable: "/opt/example",
//		Arguments:  []string{"agent-hook", "run", "--source", "example-agent-hook"},
//		Marker:     "--source example-agent-hook",
//		Hooks: []agenthook.Hook{
//			{Event: agenthook.EventPreToolUse, Matcher: agenthook.ToolBash},
//			{Event: agenthook.EventStop},
//		},
//	})
//
// Check inspects an application's registrations for Claude Code, Codex, or
// Antigravity CLI without executing hooks or changing hook config or trust.
// Starting Codex app-server may create state files and install bundled skills.
// Pass the desired InstallOptions
// directly. Set WorkspaceDir to inspect another workspace; it defaults to the
// process directory, and a missing workspace is unknown. State is ok, missing,
// outdated, untrusted, modified, disabled, foreign, or unknown; Reason and NextStep
// explain any action needed. Executable lookup uses the checking process's
// environment and PATH, with relative executable paths resolved in the workspace
// during both installation and Check.
// Plain commands use POSIX syntax. On Windows, Antigravity CLI uses cmd.exe
// syntax and Codex's commandWindows override uses PowerShell.
// Marked commands the application did not write return foreign, and missing
// registrations return missing, before inspecting disablement or starting Codex.
// Codex checks the selected workspace's effective feature, discovery, enablement,
// and trust through app-server. For discovered Codex hooks, states take precedence:
// disabled, modified, outdated, untrusted, ok. Only enabled trusted or managed
// hooks can be ok. Review hooks in Codex with /hooks, or consent during
// interactive agentsetup when it writes them.
// Claude Code has no native hook probe here: ok covers its active user
// registrations, disableAllHooks in user, project, and local settings for the
// selected workspace, and executable resolution. Managed policy remains unverified.
// Antigravity CLI checks the selected user hooks.json or the workspace's
// .agents/hooks.json for matching enabled registrations and resolves their
// executable. Use /hooks in Antigravity to inspect the active registrations.
// Raw POSIX commands inspect only the executable word; argument execution remains
// unverified. Executable expansions, compound commands, and executable lookup
// failures return unknown with the reason and a corrective step. Runtime permissions
// and successful hook execution remain unverified. A config outside
// the supported paths returns unknown. Set CODEX_HOME or CLAUDE_CONFIG_DIR to
// inspect a separate Codex or Claude Code user config.
//
// Installing a Hermes profile does not enable hooks_auto_accept. Hermes retains
// its first-use consent flow for every event and command pair. Hermes runs Stop
// (pre_verify) only after the agent changed code, not after ordinary answers.
// AgentID names a Hermes subagent except on tool events, where Hermes does not
// say that a subagent is running.
//
// Muse Code does not pass TMUX_PANE or an application's own environment
// variables to user hooks; only basic system variables and Muse's own reach the
// hook process.
//
// A command installed for multiple harnesses can use one typed Claude handler.
// Embed NoopHandler and override only the events the application needs:
//
//	type hooks struct {
//		agenthook.NoopHandler
//	}
//
//	func (hooks) PostToolUse(
//		ctx context.Context,
//		input agenthook.PostToolUseInput,
//	) (agenthook.PostToolUseOutput, error) {
//		return recordToolUse(ctx, input)
//	}
//
//	err := agenthook.Handle(ctx, agent, os.Stdin, os.Stdout, hooks{})
//
// Cursor also runs hooks from Claude Code's settings. Handle ignores Cursor's
// events for AgentClaude, so a hook installed only for Claude Code does not
// protect Cursor; install it for Cursor too. In a trusted project, Copilot CLI runs
// the hooks in .claude/settings.json beside its own, so a project hook installed
// for both agents sees each event twice.
//
// Handle translates native fields before typed dispatch, then translates the
// typed Claude-style output into the invoking harness's response format.
// CommonInput.Raw keeps the complete normalized payload so handlers can inspect
// extension fields.
package agenthook
