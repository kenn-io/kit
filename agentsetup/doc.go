// Package agentsetup coordinates setup and readiness reports for agent integrations.
// Applications provide Items for hooks, MCP, and their own checked pieces.
// Installers run once in order and must be idempotent and independent. Combine
// dependent operations in one item.
// Explicit agent names may include letters, digits, underscores, and hyphens,
// and cannot start with a hyphen. Unknown profiles have no built-in installer
// and report unknown readiness. Known profiles can install even when readiness
// inspection is unavailable.
//
// MCP setup updates a server the application wrote. For Claude Code and Codex
// it replaces launch fields and keeps user settings, dropping only the old
// connection kind's fields (a local command's env, a URL's headers) when the
// server switches between the two; app env and header values override matching
// user values. Other entries are replaced. A same-named server the application
// did not write is foreign:
// setup leaves it and reports it. Kit records the servers it wrote in a
// .<config name>.agentmcp file beside the config, and adopts an unrecorded
// server whose launch fields (the whole entry for other agents) match the
// current registration.
//
// A foreign hook or MCP server's next step names its config and says to remove
// or rename it (a hook's command must stop containing the marker), then rerun
// setup; custom items keep their own foreign next step. --replace
// (Options.ReplaceForeign) takes over every foreign item in the run.
//
// On a terminal, setup offers to trust newly written Codex hooks after listing
// their commands. Check-only and non-terminal runs do not ask or record trust.
//
// After an app consent screen, ApproveNewCodexHooks wraps installation and
// returns readiness. Serialize edits to the hook config during the call.
//
// RepairCommand supplies the next step for missing or outdated built-in items.
// Repairable custom items retain their own next step alongside that command.
// When a next step is absent, RepairCommand supplies it, or SetupCommand if
// RepairCommand is empty.
package agentsetup
