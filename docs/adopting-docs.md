---
type: Guide
title: Adopting the Kenn documentation profile
description: Use the Kenn OKF metadata profile and check meaningful documentation edits.
generated: { by: claude-code/claude-opus-5-5, at: "2026-11-24T16:37:57Z" }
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

List Kenn-managed skills with repeatable `-managed-skill 'skills/*/SKILL.md'`
only after confirming their loaders and sync targets preserve nested YAML
mappings. This
profile is a Kenn extension, not strict Agent Skills metadata, which allows
only string values. Portable, third-party, and imported skills stay unlisted
and untouched; symlinked skill files and all bundle resources, assets,
templates, and fixtures are skipped. A tracked repository-root `SKILL.md` makes
the repository root its bundle, whether or not the skill is listed. All
descendants, including nested `SKILL.md` templates, are bundle resources and
remain protected from `-fix`. With an unlisted root skill, an unscoped
scan reports ambiguous document scope instead of a clean zero-file result.
Use explicit ordinary-document paths for read-only checks; fixes never rewrite
root-bundle descendants. Only live tracked skill files define boundaries; deleting
a root skill restores ordinary document checks. The legacy profile keeps its
existing document checks alongside a root skill.

## Layout and indexes

```yaml
metadata:
  type: Skill
  generated: { by: codex/gpt-6.2-astra, at: "2026-11-19T08:00:00Z" }
  status: deprecated # only when the skill has been retired
```

Validation accepts quoted and native YAML timestamps, including offsets and
date-only values, as for ordinary documents. Kenn producers emit quoted UTC
date-times. Compatible loaders and sync paths must be confirmed by callers
before opting in; these metadata checks do not establish loader compatibility.
Equivalent block and flow mappings are accepted, including a flow-style root.
Document symlinks are followed only when their resolved targets stay inside
the supplied repository boundary.
Omitted `metadata.status` means stable; use draft for provisional skills. If a
retired skill is retained, set `metadata.status: deprecated` and link to its
replacement when one exists. Unknown status strings remain unchanged and
are excluded from current knowledge, as for ordinary documents. Extension
keys are permitted inside `metadata` and `metadata.generated`, including `x-`
keys. The fixer leaves status and native fields alone.
The `-fix` option re-encodes the header, preserving native values while their
layout, such as indentation and folded scalars, may change.

Files inside a skill bundle carry no YAML frontmatter: no OKF keys and no
`title`. The Agent Skills format defines frontmatter only for `SKILL.md`, and
agents read bundle resources whole, so a header there costs tokens and nothing
reads it. The skill's `metadata.generated` covers the whole bundle.

Under `-changed`, meaningful skill edits, including status changes, require
updating `metadata.generated.at` to a later edit time and
`metadata.generated.by` to the editor. A change to any tracked file in a
managed skill's bundle counts as a skill edit: adding, deleting, or changing
the bytes of a resource, script, asset, or template. Markdown resources follow
the document rule, so formatting-only edits do not count, and neither do
mode-only changes. Each tracked file belongs to the nearest enclosing managed
skill. Only a managed nested skill owns its own subtree; an unmanaged nested
`SKILL.md`, such as a template, and every file under it are resources of the
skill that encloses it, so editing them requires restamping that skill.
