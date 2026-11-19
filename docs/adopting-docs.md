---
type: Guide
title: Adopting the Kenn documentation profile
description: Use the Kenn OKF metadata profile and check meaningful documentation edits.
generated: { by: codex/gpt-6.1-sol, at: "2026-11-19T16:21:15Z" }
---

# Adopting the Kenn documentation profile

Kenn applies a documentation profile to tracked Markdown based on the
[pinned OKF v0.3 specification](https://github.com/open-knowledge-format/open-knowledge-format/blob/527e81af/SPEC.md).
OKF itself requires only `type`. Kenn also requires a nonempty `title` and
`description`, and `generated` recording the actor and the UTC time of the
last meaningful edit. Validation accepts RFC 3339 date-times with an offset
and quoted or native `YYYY-MM-DD` dates (midnight UTC). A date-time without
an offset is invalid. Kenn producers write the actual edit time in UTC,
ending in `Z`, rather than reducing precision to a date. Use Guide for instructions,
Reference for facts and formats, and Explanation for architecture and research.

Write provenance on one line, for example:
`generated: { by: codex/gpt-6.2-astra, at: "2026-11-19T08:00:00Z" }`.
For an agent-authored edit, name the actual coding tool and model/version as
`<producer>/<version>`. Use `human:<id>` only for a hand-authored edit, not
the owner of the repository or the person who approved an agent's change.
For an automated process, use `process:<id>`. If the actor is unknown, ask
rather than infer it from Git credentials. Generation does not imply review.
The fixer writes an inline mapping; equivalent block mappings remain readable.

The known top-level `status` values are `stable`, `draft`, and `deprecated`. An
omitted status means stable; explicitly marking a page stable does not mean it
has been independently verified. Use draft for intentionally provisional
content. If a retired page is retained, set `status: deprecated` and link to
its replacement when one exists, optionally using `superseded_by`. Unknown
status strings are preserved, never interpreted as stable; current-knowledge
views exclude them. Null, empty string, and empty list status values mean
omitted; other present values must be strings. The check
cannot infer retirement from a filename or age. The fixer never sets or changes
status.

`README.md`, `AGENTS.md`, and `CLAUDE.md` files never take frontmatter at any
depth. The check also excludes `SKILL.md` files, release notes, changelogs,
`.github`, `testdata`, `vendor`, and `node_modules`. Conventional
`release-notes.md` and `release_notes.md` basenames (also uppercase) are
excluded at every depth.
It also skips all Markdown inside skill bundles. Reserved `index.md` files
are not concepts: they need no type or generated fields. A bundle-root index
may contain `okf_version: "0.3"`, `title`, `description`, `license`, and
extension keys. Regeneration must preserve that frontmatter. `log.md` must
have no frontmatter, and the fixer never adds one. Add `-exclude GLOB` for other
exceptions. Globs use `**` for any number of directories. Path arguments limit
the check to tracked files; put flags before paths.

Configure repeatable path rules such as `-type-rule 'docs/reference/**=Reference'`.
Rules must agree where they overlap. Run `kennlint frontmatter -fix` with
those rules and `-by <actor>` to fill missing fields. When it adds
`generated.at`, the fixer stamps the current UTC time. Converting a page records
the actual converting actor and time, not an invented original author or old
edit time. Git retains earlier history. The fixer takes an H1 title only when it is the first block; supply a
missing description with
`-description 'Text'` for a single selected file. It preserves valid values
and the Markdown body and reports metadata it cannot determine. Track new
files before checking them. When it completes a conversion and adds generated
provenance, the fixer removes `last_edited`. Correct malformed or invalid
metadata manually.

Run the read-only check in CI with `-changed` set to the pull request base SHA
and a full Git history. A meaningful content or metadata edit must change
`generated.at` to a later edit time and set `generated.by` to the editor; the
same actor may edit again. The actor is advisory: the check verifies the
timestamp, not who made the edit. Formatting-only changes and verification-only updates do not require a
timestamp change. Link destination changes remain meaningful because the
validator cannot distinguish a repair from a change of meaning. Fix a stale timestamp by hand; `-fix` never bumps an existing
timestamp. Kit runs the read-only `make lint-frontmatter` or
`make lint-frontmatter-changed` check. On failure the Make target prints
`fix locally: make fix-frontmatter`; that target runs the fixer with Kit’s
rules, and `BY=<actor>` supplies the actor. Other repositories can use
the same check and fix target pattern. CI does not write files.

Repositories migrating after Kit can temporarily pass `-legacy` to retain the
`last_edited` profile. Remove this bridge as each repository adopts the Kenn
OKF profile; it is not an alternative standard.

## Sources and links

See [sources and links](guides/adopting-docs.md#sources-and-links).

## Skills

See [skills](guides/adopting-docs.md#skills).

## Layout and indexes

See [layout and indexes](guides/adopting-docs.md#layout-and-indexes).
