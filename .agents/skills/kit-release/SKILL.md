---
name: kit-release
description: Use when publishing a Kit release or adopting a Kennembed bundle.
---

# Releasing Kit

Fetch tags and review the changes since the previous Kit tag on origin/main.
Kennembed ships independently from https://github.com/kenn-io/kennembed.
Compare its latest published release with `BundleTag` in `embedlocal/embedassets/bundles.go`.
If a newer bundle is needed, adopt it before tagging Kit. Historical releases
through `kennembed/v0.3.0` remain in Kit.

## 1. Adopt the bundle in Kit

1. Download `bundles.go` and `SHA256SUMS` from the release. Check that each
   pinned asset's `Digest` matches `SHA256SUMS` and that each `Size` matches the
   asset size `gh release view vX.Y.Z --repo kenn-io/kennembed --json assets` reports.
2. Replace `embedlocal/embedassets/bundles.go` with the downloaded file.
3. Update the "current pin" sentence under "Developing and releasing
   kennembed" in `docs/kennembed.md`, and its `generated` stamp.
4. Run `go test ./embedlocal/embedassets ./embedlocal`. Then run a fresh install
   into a temporary data directory on this machine's platform. The installer
   should download the new archive and verify its size and SHA-256.
5. Open a pull request. Merging it needs the user's approval.

The section is done when the adoption pull request is merged and CI on `main`
passed for the merge commit.

## 2. Release Kit

1. Pick the version. Use a minor bump for new exported API or anything callers
   must act on, and a patch bump for fixes and bundle adoptions only.
2. Run `git fetch origin --tags` again so the candidate includes any adoption
   that merged during this run. On the `origin/main` commit you will tag,
   check that CI passed and that
   `git show <sha>:embedlocal/embedassets/bundles.go` pins the newest published
   Kennembed release. Stop and go back to section 1 if it does not.
3. Write the notes in the style of earlier releases (`gh release view <prev>`).
   Use a `## Changes` list with one bullet per user-visible change and its pull
   request number. Add an upgrade section first when callers must do
   something. End with a full changelog compare link. Leave out Renovate, CI,
   and internal-only commits.
4. Tag, push, and publish:
   `git tag -a vX.Y.Z <sha> -m vX.Y.Z`,
   `git push origin refs/tags/vX.Y.Z`, then
   `gh release create vX.Y.Z --verify-tag --title vX.Y.Z --notes-file <file> --latest`.
5. Confirm the module proxy serves it:
   `GOPROXY=https://proxy.golang.org go list -m go.kenn.io/kit@vX.Y.Z`.

The release is done when `git show vX.Y.Z:embedlocal/embedassets/bundles.go`
pins the newest published Kennembed tag, the release is marked Latest,
and the proxy returns the version. Then work through
`docs/post-release-checklist.md`.
