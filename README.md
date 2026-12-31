<h1 align="center">kit</h1>

<p align="center">
  <a href="https://go.dev"><img src="https://img.shields.io/badge/Go-1.27.5+-00ADD8?logo=go" alt="Go 1.27.5+"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-blue.svg" alt="License: Apache 2.0"></a>
  <a href="https://pkg.go.dev/go.kenn.io/kit"><img src="https://pkg.go.dev/badge/go.kenn.io/kit.svg" alt="Go Reference"></a>
</p>

<p align="center">
  <a href="https://pkg.go.dev/go.kenn.io/kit">API Reference</a> ·
  <a href="docs/README.md">Documentation</a> ·
  <a href="AGENTS.md">Agent Guide</a>
</p>

**Reusable Go building blocks for Kenn CLI and developer tools.**

kit is the shared foundation under kenn-io applications such as kata,
roborev, docbank, agentsview, and forge. Packages are small, app-neutral, and
usable by more than one caller: no product-specific config, database state, UI
behavior, or provider workflows live here.

## What you can do

- **Decode text as UTF-8.** [`textdecode`](textdecode/) streams text using a supplied charset or an HTML declaration.
- **Shorten text without breaking a character.** [`textcut`](textcut/) cuts
  text to a limit in bytes or code points, keeping accented letters and emoji
  whole.
- **Turn HTML into plain text.** [`htmltext`](htmltext/) keeps paragraph
  breaks, table rows and cells, and image alt text. It can also add web and
  email addresses after link text.
- **Line up terminal tables.** [`termtext`](tui/termtext/) writes columns that
  stay aligned when values contain Japanese, Chinese, or emoji.
- **Build agent-aware CLIs.** `agentcli` builds command lines for supported
  coding-agent CLIs, `agenthook` installs hooks into agent harnesses,
  `agentmcp` publishes and lists running MCP servers and registers them in agent configuration files,
  [`agentsetup`](agentsetup/) supplies hook lifecycle commands and runs
  idempotent setup items with readiness reports, and
  `clisearch` finds runnable commands from task descriptions.
- **Refuse stray words.** `cliargs` returns an error when a command is given a
  word it doesn't take, such as `tool pause ../other-repo`, or a misspelled
  subcommand, except under Cobra's `help`.
- **Refuse blank options.** `cliflag` returns an error when an option you name
  is set to a blank value, such as `--account "$ACCOUNT"` with `ACCOUNT` unset.
- **Store content safely.** `packstore` keeps a mixed loose-and-packed
  content-addressed store, `pack` implements the sealed-immutable pack
  container format, and `backup` snapshots metadata plus content-addressed
  file trees.
- **Edit TOML without reformatting it.** `configedit` changes settings and list
  rows, keeping comments and leaving unrelated lines as written. Changing a
  value written inline (`[...]` or `{...}`) rewrites that whole value on one
  line.
- **Write files without corruption.** `atomicfile` writes so readers see old
  or new content, never a partial file; `safefileio` hardens file I/O for
  local runtime state.
- **Run local daemons.** `daemon` provides reusable infrastructure for the
  background daemons behind CLI tools, and `lifecycle` runs the start and
  stop hooks of an [fx](https://pkg.go.dev/go.uber.org/fx) application so a
  process releases its database, locks, and listeners on every exit path.
  `pathenv` finds tools installed after a Windows daemon started.
- **Recognize direct local requests.** [`localrequest`](localrequest/) reports
  whether an HTTP request came over a Unix socket or from a loopback address
  without forwarding headers. Apps can use it in place of their own copies of
  this check. A local proxy that adds no such headers looks like a direct client.
- **Add embeddings and vector search.** `embedclient`, `embedconfig`,
  `embedfit`, `embedlocal`, `embedmodel`, and [Kennembed](https://github.com/kenn-io/kennembed) cover endpoints,
  token budgets, and a local embedding server; `vector` searches the
  resulting vectors backend-neutrally.
- **Handle filesystems portably.** `fslink` classifies and creates symlinks
  and Windows junctions, `fsname` cleans names for every modern OS and file
  system, and `pathresolve` canonicalizes paths for containment checks.
- **Stop a program and everything it started.** [`processtree`](processtree/)
  runs a command so that canceling or timing out also stops its helper
  programs, and returns within a time you set even if one holds the output open.
- **Keep JSON numbers exact.** [`jsonexact`](jsonexact/) preserves numeric
  literals decoded into `any` without rounding IDs through `float64`.
- **Work with time.** `civiltime` gives the instants that make
  up a `civil.Date` in an IANA zone, including days that skip or repeat
  midnight and dates a zone skipped. `clock` gives code a replaceable current
  time, fixed from the environment only in builds tagged `screenshots`.
- **Make captures reproducible.** `capturecheck` rejects PNG files that record
  when they were written, sets a stable environment for captured programs,
  and compares the output trees of two capture runs.
- **Generate release installers.** `kennlint install-scripts` writes an app's
  `install.sh` and `install.ps1` from shared templates and the app's
  `scripts/install.yml`.
- **Share development tooling.** `lint` owns the shared Go lint policy,
  `logging` builds reusable slog loggers, `openssh` orchestrates an OpenSSH
  client, `telemetry` wraps OpenTelemetry and anonymous usage events,
  `spill` moves oversized in-memory lists to a temporary file, `hometest`
  isolates a test's home directory, `porttest` gives tests an address that
  refuses connections, and
  [`provenance`](provenance/) defines the `version --json` record a release
  binary prints and checks an extracted or installed binary against the
  version, full commit, reported timestamps, and distribution its pipeline
  expects.

## Installation

```sh
go get go.kenn.io/kit@latest
```

kit requires Go 1.27.5 or later. Import the packages you need; each carries
its own Go documentation and package-level agent guidance.

## Documentation

- [API reference](https://pkg.go.dev/go.kenn.io/kit) on pkg.go.dev

### Development

- [Developing kit](docs/development.md)
- [Kit threat model](THREAT-MODEL.md)

### Adoption

- [Task-based command discovery](clisearch/README.md)
- [Local embedding server installation](docs/kennembed.md)
- [Adopting packed content storage](docs/adopting-packstore.md)
- [Adopting the shared Go lint policy (kennlint)](docs/adopting-kennlint.md)
- [Daily screen reports](telemetry/posthog/daily.md)
- [Confirmed milestone delivery](telemetry/posthog/delivery.md)
- [PostHog event fields](telemetry/posthog/fields.md)

### Architecture

- [Streaming pack I/O](docs/architecture/streaming-pack-io.md)

### Formats

- [Backup repository and pack format](backup/FORMAT.md)

## Agent guide

Coding agents working in this repository should read [AGENTS.md](AGENTS.md).

## Contributing

We welcome bug reports and feature requests from everyone. To protect our users'
security, we accept pull requests only from trusted collaborators, so please do
not send unsolicited ones. See [CONTRIBUTING.md](CONTRIBUTING.md) for how to
report a problem, request a feature, or become a collaborator.

## License

kit is licensed under the [Apache License, Version 2.0](LICENSE).
