---
type: Guide
title: "Shared CLI design guidance"
description: "Help, flag, output, result hint, error, exit code, and migration conventions for kenn-io CLIs, grounded in Kata, Roborev, and Docbank."
generated: { by: codex, at: "2026-11-21T19:55:11Z" }
---

This page moved to [guides/cli-design.md](guides/cli-design.md).

# Shared CLI design guidance

See [this section](guides/cli-design.md#shared-cli-design-guidance).

## Source changes

See [this section](guides/cli-design.md#source-changes).

## Root help is the agent's manual

See [this section](guides/cli-design.md#root-help-is-the-agents-manual).

## Group commands by task

See [this section](guides/cli-design.md#group-commands-by-task).

## Leaf help says what happens and what comes back

See [this section](guides/cli-design.md#leaf-help-says-what-happens-and-what-comes-back).

## Common flags for changing state

Use the same flag for the same promise. These are not global flags: add one
only to a command that supports its behavior.

| Flag | Promise |
| --- | --- |
| `--dry-run` | Preview what this invocation would change, without applying it. |
| `--apply` | On a command that previews by default, perform the proposed changes. This does not answer a confirmation prompt. |
| `--yes` | Answer an ordinary confirmation prompt affirmatively. It does not grant permission, bypass validation, or supply a required exact-match confirmation. |
| `--force` | Override a **named** precondition. Say which one in help. If the flag only answers a prompt, use `--yes` instead. |

A dry run uses the same target selection and validation as apply wherever
possible. Report what would change, including when nothing would change. Do
not write target files or settings, enqueue work, send mutating requests, or
perform the operation and roll it back. Say what cannot be checked until
apply; a successful preview does not reserve the target or guarantee success.
Read-only probes can be necessary. Name significant probes in help, including
any incidental effects of existing implementations (for example, starting a
daemon or taking a temporary lock). Do not claim those paths are side-effect
free. New previews should not initialize durable state.

A readiness check answers "is it ready?", not "what would change?" A command
that saves a plan creates an artifact. Neither is a dry run just because it
does not apply the target change. Likewise, enabling `--yes` or `--force`
must not turn a requested dry run into an apply.

For a released equivalent such as `--dry`, **add** `--dry-run` rather than
replacing the old spelling. Keep existing scripts working; use the canonical
name in help examples, completions, recovery hints, and docs. For example,
[Kata v0.19 removed `--dry-run` on `close` and `move`][kata-dry-migration].
Adopting the shared spelling there means restoring it as an alias, not
reversing the break for another set of users. Map equivalent flags to the
same plan path, output, and exit status. Reject contradictory explicit values
(e.g. `--dry --dry-run=false`) before work begins, regardless of argument
order. Also reject conflicting preview/apply requests rather than letting the
last flag silently enable a write.

## Put complete request bodies beside the command that accepts them

See [this section](guides/cli-design.md#put-complete-request-bodies-beside-the-command-that-accepts-them).

## Output modes

See [this section](guides/cli-design.md#output-modes).

## Empty and partial results say why

See [this section](guides/cli-design.md#empty-and-partial-results-say-why).

## Errors tell the agent what to run next

See [this section](guides/cli-design.md#errors-tell-the-agent-what-to-run-next).

### JSON error envelope

See [this section](guides/cli-design.md#json-error-envelope).

### Exit codes

See [this section](guides/cli-design.md#exit-codes).

### Crashes

See [this section](guides/cli-design.md#crashes).

## Migrate released commands deliberately

See [this section](guides/cli-design.md#migrate-released-commands-deliberately).

## Test the help, not just the code

See [this section](guides/cli-design.md#test-the-help-not-just-the-code).
