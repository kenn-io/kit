---
type: Guide
title: "Post-release documentation checklist"
description: "Reconcile release notes, upgrade guidance, and contributor credit after a Kenn project release."
generated: { by: claude-code/claude-opus-5.5, at: "2026-11-29T13:25:53Z" }
---

# Post-release documentation checklist

Run this checklist after a Kenn project publishes a release. Each release is a
`vX.Y.Z` tag with a GitHub release. Some projects also keep longer notes in
`docs/releases/vX.Y.Z.md`, as Kit does, or a changelog, as kata does. Check
those files with the GitHub release notes.

- [ ] Compare the release notes with the pull requests merged between the
  previous tag and the new one. `git log --oneline vPREV..vX.Y.Z` lists them.
  Remove entries for work that merged after the tag.
- [ ] Check version claims and upgrade guidance against the source at the tag.
  Update prerequisites, migration steps, and rollback guidance that changed.
- [ ] If the project credits contributors, check that each credited pull
  request shipped in this release and that no shipped contributor is missing.
- [ ] Open each release page and link you changed. Check the version, date, and
  anchors against the published release.

[kata#1040](https://github.com/kenn-io/kata/pull/1040) applied these checks to
kata's 0.23.0 changelog, upgrade docs, and contributor credits.
