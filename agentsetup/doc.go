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
// it replaces the launch, env, header and bearer values and keeps the user's
// other settings on the same transport; other agents' entries are replaced
// whole. A same-named server the application did not write, such as one
// another manager owns, is foreign: setup leaves it and reports foreign, and
// --replace (Options.ReplaceForeign) takes it over. Kit records the servers it
// wrote in a .<config name>.agentmcp file beside the config. A server
// registered before this version is adopted when it matches the current
// registration exactly; any other needs --replace once.
//
// On a terminal, setup offers to trust newly written Codex hooks after listing
// their commands. Check-only and non-terminal runs do not ask or record trust.
//
// RepairCommand supplies the next step for missing or outdated built-in items.
// Repairable custom items retain their own next step alongside that command.
// When a next step is absent, RepairCommand supplies it, or SetupCommand if
// RepairCommand is empty.
package agentsetup
