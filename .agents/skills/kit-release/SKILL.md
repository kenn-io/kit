---
name: kit-release
description: Use when cutting, tagging, or publishing a Kit release (`vX.Y.Z`) or a kennembed release (`kennembed/vX.Y.Z`), or when adopting a new kennembed bundle in Kit.
---

# Releasing Kit and kennembed

This repository ships two things from one `main`:

- **Kit**, the root module, tagged `vX.Y.Z`.
- **kennembed**, the nested module and its native bundles, tagged `kennembed/vX.Y.Z`.

A Kit tag installs whatever bundle `internal/embedassets/bundles.go` pins at
that commit. The order is therefore fixed: **kennembed release, then adoption
in Kit, then the Kit release.** Tagging Kit before the adoption lands ships the
old bundle and forces a Kit patch release to pick up the new one.

## 1. Decide what ships

1. Run `git fetch origin --tags` and use `origin/main` as the candidate.
2. List the commits since each line's last tag:
   - Kit: `git log --oneline "$(git describe --tags --abbrev=0 --match 'v[0-9]*' origin/main)"..origin/main`
   - kennembed: `git log --oneline "$(git describe --tags --abbrev=0 --match 'kennembed/v*' origin/main)"..origin/main -- kennembed .github/workflows/kennembed.yml .github/scripts/stage-onnx.py .github/licenses`
3. Decide whether the bundle changed. It changed if a commit alters
   `kennembed/`, or the packaging inputs above in a way that changes the
   archives (bundled libraries, the shim build, backends, or notices). It also
   changed if `kennembed/go.mod` now pins a Kit revision whose changes reach a
   package that `GOWORK=off go -C kennembed list -deps ./...` lists. Renovate's
   `update go.kenn.io/kit digest` commits move that pin. CI-only workflow edits
   do not change the bundle.
4. Compare `BundleTag` in `internal/embedassets/bundles.go` on `origin/main`
   with the newest published `kennembed/v*` release. A newer release means an
   adoption is pending.

The section is done when you have a list of user-visible changes for each line and
know two things: whether a kennembed release is needed, and whether an adoption
is pending. Go to section 2 for a release, section 3 for a pending adoption only,
and section 4 when neither applies.

## 2. Release kennembed

1. Pick the version. Use a patch bump when the protocol and HTTP API are
   unchanged, and a minor bump otherwise.
2. Check that CI passed on the commit you will tag: `gh run list --branch main --workflow CI --limit 3`.
3. Tag and push:
   `git tag -a kennembed/vX.Y.Z <sha> -m "kennembed vX.Y.Z"` then
   `git push origin refs/tags/kennembed/vX.Y.Z`.
4. The tag push runs `.github/workflows/kennembed.yml`. It publishes a GitHub
   release with five archives, `SHA256SUMS`, and a generated `bundles.go`. It
   marks the release as not Latest, so the Kit release keeps that label. Wait
   for the run in the background.
5. Release notes come from `kennembed/release-notes/vX.Y.Z.md` at the tagged
   commit when that file exists. Otherwise set them after the run with
   `gh release edit kennembed/vX.Y.Z --notes-file <file>`. Say whether the
   protocol changed and link the compare view against the previous
   `kennembed/v*` tag.

The section is done when the release page lists all five archives, `SHA256SUMS`,
and `bundles.go`.

## 3. Adopt the bundle in Kit

1. Download `bundles.go` and `SHA256SUMS` from the release. Check that each
   pinned asset's `Digest` matches `SHA256SUMS` and that each `Size` matches the
   asset size `gh release view kennembed/vX.Y.Z --json assets` reports.
2. Replace `internal/embedassets/bundles.go` with the downloaded file.
3. Update the "current pin" sentence under "Developing and releasing
   kennembed" in `docs/kennembed.md`, and its `generated` stamp.
4. Run `go test ./internal/embedassets ./embedlocal`. Then run a fresh install
   into a temporary data directory on this machine's platform. The installer
   should download the new archive and verify its size and SHA-256.
5. Open a pull request. Merging it needs the user's approval.

The section is done when the adoption pull request is merged and CI on `main`
passed for the merge commit.

## 4. Release Kit

1. Pick the version. Use a minor bump for new exported API or anything callers
   must act on, and a patch bump for fixes and bundle adoptions only.
2. Run `git fetch origin --tags` again so the candidate includes any adoption
   that merged during this run. On the `origin/main` commit you will tag,
   check that CI passed and that
   `git show <sha>:internal/embedassets/bundles.go` pins the newest published
   `kennembed/v*` release. Stop and go back to section 3 if it does not.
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

The release is done when `git show vX.Y.Z:internal/embedassets/bundles.go`
pins the newest published `kennembed/v*` tag, the release is marked Latest,
and the proxy returns the version. Then work through
`docs/post-release-checklist.md`.
