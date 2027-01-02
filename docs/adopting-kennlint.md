---
type: Guide
title: "Adopting the shared Go lint policy (kennlint)"
description: "Adopt the shared Go lint policy, workflow checks, Markdown frontmatter validation, and repeated runs of changed tests."
generated: { by: claude-code/claude-opus-5-6, at: "2027-01-02T14:54:04Z" }
---

# Adopting the shared Go lint policy (kennlint)

`go.kenn.io/kit/lint` owns the Go lint policy for kenn-io repositories: a
canonical golangci-lint configuration, custom analyzers, and a
golangci-lint module plugin that runs them. This document explains how to put a
repository on the shared policy and how to keep it there.

The policy assumes the Go language version in kit's `go.mod` or newer. Some
rules point at APIs that older toolchains lack: the `errors.As` ban expects
`errors.AsType` (Go 1.26), `usetesting` expects `t.Context()` (Go 1.24), and
`sleeptest` and `deadlinetest` expect `synctest.Test` (Go 1.25). A repository
on an older language version should raise it before adopting, or disable those
rules in its overlay until it can.

## What you get

**One configuration.** golangci-lint has no configuration inheritance, so each
repository used to copy a config and drift. Instead a repository commits only
an overlay with its local additions, and `kennlint config` renders the merged
`.golangci.yml` from the canonical file plus the overlay. A `-check` mode fails
CI when the committed file is stale.

**Kit analyzers** cover checks that off-the-shelf linters miss. They run
under `kennlint`. The separate `kennnolint` linter requires kit suppressions
to name known rules and give a reason:
`//nolint:kennlint // <rule>[,<rule>...]: <reason>`. The label documents the
exception; golangci-lint still suppresses every `kennlint` analyzer on that
line, whichever rule the label names.

`deadlinetest` and `benchtest` stay enabled by default through `kennlint`,
including on routine plugin upgrades. `kennnolint` has a custom definition in
the canonical configuration but remains disabled there; kit enables `kennnolint`
in its overlay.

| Analyzer | Reports |
| --- | --- |
| `benchtest` | Wall-clock duration comparisons, process-global memory or allocation probes (`testing.AllocsPerRun`, `runtime.ReadMemStats`, `debug.ReadGCStats`, `debug.SetMemoryLimit`, `growthtest.Allocs`, `growthtest.Fastest`), env-gated or timed scale drills, 1000+ iteration loops or SQL row generators, and 16 MiB+ `os.File.Truncate` fixtures inside `func Test*(t *testing.T)` and package-local `*_test.go` helpers reachable from them. `synctest.Test` bubbles exempt only the wall-clock timing checks. Enabled by default; set `benchtest.enabled: false` in plugin settings only while burning down a documented backlog. |
| `sqlclosecheck`, `rowserrcheck` | SQL resource closure and iteration errors, including returned ownership and shared scanners across packages. The kit versions extend the upstream checks; do not enable the duplicate built-in checks. |
| `interfacecheck` | Mark a base interface declaration with `//kit:interfacecheck`. Types implementing that base must assert each exported, non-generic interface in its package whose explicitly declared method IDs overlap the type's declared methods. Requires package-level `var _ I = (*T)(nil)` assertions in production and test files; the compiler checks signatures. Generics and aliases are intentionally unsupported: generic interfaces, interface aliases, constraint interfaces, and generic types are skipped. Markers propagate to dependents through analysis facts. |
| `testifyhelper` | Imports and assertion objects must be named `assert` or `require`. Set `testifyhelper.require-helpers: true` in plugin settings to also require local helpers for repeated package calls; the default is false for both libraries. Parent scopes retain package calls when nested functions need package access. Run with `--fix` to apply object-aware renames and, when enabled, local-helper conversions. A name is reported without a fix when a rename could change what the test checks. Fixes that affect each other need another `--fix` run. |
| `sleeptest` | `time.Sleep` in a `_test.go` file outside a `synctest.Test` bubble. Wall-clock sleeps make tests slow and timing-dependent. A bubble is the body of the function passed to `synctest.Test`, inline or by name, at any nesting depth including goroutines. A helper that sleeps and is only called from inside a bubble is still reported: give it a channel to wait on instead. Dot-imported and parenthesized `time.Sleep` calls match too. Packages named `testutil` or ending in `test` are checked too (`helper-packages`, default on). Set `eventually: true` to also report testify `Eventually`, `EventuallyWithT`, and `Never`, and their `f` variants, outside bubbles; that is off by default because some repositories endorse `Eventually` for awaiting a fake's channel. |
| `deadlinetest` | Sub-second wall-clock budgets in `_test.go` files outside a `synctest.Test` bubble: `context.WithTimeout` and `WithTimeoutCause`, `context.WithDeadline` and `WithDeadlineCause` written as `time.Now().Add(d)`, `time.After`, `time.NewTimer`, `time.AfterFunc`, and the `waitFor` of testify's `Eventually` and `EventuallyWithT` and their `f` variants. A budget under 1s fails on a loaded CI runner even when the code is right; wait on a real event or run the test in a bubble. Duration fields in keyed and positional struct literals, including implicit pointer literals, plain `=` field assignments, duration arguments to statically resolved same-module functions and methods, and standalone `time.Now().Add(d)` deadlines are also checked. For duration fields and helper arguments, field and formal parameter names must have timeout, deadline, budget, or wait as a camelCase or snake_case word, singular or plural, ignoring case. Polling intervals, ticks, and retry delays are not checked: a short cadence speeds a test up and cannot fail it. Standalone `time.Now().Add(d)` checks apply regardless of the destination name. Record ages and generic durations are outside this vocabulary. Duration elements in maps and slices, closures, and interface calls are outside the statically resolved scope. By default, only constant budgets are reported, and zero and negative ones only for polling assertions, which still pass or fail by timing. Testify's `Never` and `Neverf` are reported only with a zero or negative budget, which passes vacuously: a short positive window checks fewer times on a loaded runner but cannot fail. Same-module helper calls from `_test.go` files are checked, including calls into helper packages; helper package source files themselves are skipped by default. Two cases are legitimate `//nolint:kennlint // deadlinetest: <reason>` exemptions: a test whose asserted result is the deadline expiring, and a `select` on `time.After` that shows an event does not happen. With sleeptest's `eventually: true`, a sub-second `Eventually` or `EventuallyWithT` call gets one diagnostic from each analyzer; `//nolint:kennlint // sleeptest,deadlinetest: <reason>` covers both. A repository with a backlog can list `deadlinetest` under the `kennlint` plugin's `disable` settings while it burns it down. |
| `errcollapse` (opt-in) | An `if` joins a local error check and a domain condition with `||`, anywhere in the chain, and then drops the error: it returns a non-error value or a different error, or it leaves the loop or switch that declares the error with `continue` or `break`. `nilerr` already reports a nil error result, so that exit is left to it; the standalone `kennlint run` does not include `nilerr`, so run both. A chain of only error checks is exempt, and so are an error that outlives the loop, an error a closure or deferred handler still reads, and an error held in a struct field. Handle the error in its own branch first. |
| `logdrop` (opt-in) | In a function that has an error result, an error branch uses the error only in standard log or slog output and then returns a nil error. A `continue` or `break` counts only when the statement right after the loop or switch returns a nil error, so a retry loop that gives up with an error is not reported. A function that mentions its named error result anywhere is not checked, because an earlier assignment or a deferred handler can still return a failure. Messages built with `err.Error()`, string concatenation, `fmt.Sprintf`, or slog attributes count as log output. A function with no error result, such as an HTTP handler or a worker loop, is not checked, because logging is all it can do. Returning a different error is not reported. Sending, storing, or passing the error to another function counts as handling it. Return the error with context. |
| `literaltimeout` (opt-in) | A number or a bare time unit written inline as a production context timeout, a deadline built with `time.Now().Add`, or an HTTP client timeout, in a literal or assigned to `Timeout` later. Use configuration or a named policy constant. An expression built only from the program's own named constants, such as `total - pause`, `time.Duration(requestBudget)`, or a named count of a time unit like `retries*time.Second`, is accepted, and so is zero. `mnd` reports the same literals for every number in a repository; this check covers only deadlines. A deadline stored in a variable before `context.WithDeadline` is not followed. Set `literaltimeout.allow` to exact import paths or fully qualified functions, such as `example.org/service.NewClient` or `(*example.org/service.Client).Open`. The standalone flag `-literaltimeout.allow` is repeatable. |
| `packagesize` (opt-in) | A package with more than 100,000 lines of Go, tests included and generated files excluded. Go compiles, tests, vets and lints a package as a whole, so an edit anywhere in it repeats all of that work. Set `packagesize.max-lines` for another limit. List each larger package in `packagesize.ceilings` with its current size, as `example.org/app/internal/store=160000`: it can then shrink but not grow. An external test package (`foo_test`) counts separately, under the import path with `_test` at the end. The report is on the package clause, so `new-from-rev` and `new-from-merge-base` hide it. Where these are set, run the check as its own step. It does not read the plugin settings, so repeat the limits: `kennlint run -optional -packagesize -packagesize.max-lines=100000 -packagesize.ceiling=example.org/app/internal/store=160000 ./...`. The flag `-packagesize.ceiling` is repeatable. |
| `cleanuporder` (opt-in) | Flags tests that can close a database or remove a directory before a worker using it stops. Go runs deferred calls before test cleanups and runs cleanups in reverse registration order. Create the directory and register the database cleanup before registering the worker’s stop with `t.Cleanup`. The check compares straight-line registrations on the same test. It looks for direct dependencies in constructors, field assignments and goroutines, including setup helpers with a known shutdown order. It can miss indirect dependencies and flag workers that have already stopped. It checks `_test.go` files and `testutil` or `*test` packages. |
| `detachedctx` (opt-in) | A `context.WithoutCancel` result reaches a blocking SQL operation, dial, resolver lookup, TLS handshake, or HTTP server shutdown. Give the detached work its own deadline with `WithTimeout` or `WithDeadline`. The check follows local aliases, `WithValue`, cancel-only children, and a variable that closures capture when it is assigned once, as deferred cleanup does. It stops at unknown calls, control-flow merges, struct fields, and variables assigned more than once. |
| `compatmarker` (opt-in) | A line comment starting with `// compat:until=<version>` has an invalid version or is due for removal. Set `compatmarker.current-version` to the released module version (standalone flag `-compatmarker.current-version`). Go module semantic versions may omit the leading `v`. A marker expires at equality, including normal prerelease ordering. Remove the shim or advance its version with a reason. |
| `errtext` | Deciding on error identity by matching `err.Error()` text: `strings.Contains(err.Error(), …)`, `err.Error() == …`, and similar. Use `errors.Is` or `errors.AsType`. Test files are skipped unless `errtext.include-tests` is set. |
| `sqlcheck` | SQL `CHECK` constraints and `CREATE TYPE ... AS ENUM` in Go string literals outside tests. A CHECK locks a validation rule into the schema, so every change to the rule (most often a new allowed value for a status-like column) needs a migration that rewrites the constraint. Validate in application code or keep allowed values in a lookup table. `kennlint sql` applies the same check to `.sql` migration files. |
| `nohttpmux` | `Handle`/`HandleFunc` on `*http.ServeMux` or the default mux outside tests, for repositories that route every operation through a typed API layer such as Huma. Disable it in repositories that serve plain `net/http`. |

`kennlint analyzers` prints this list from the binary.

`interfacecheck` discovers marked bases in the analyzed package and its transitive imports through analysis facts.

`benchtest` checks `func Test*(t *testing.T)` bodies and package-local `*_test.go` helper functions reachable from them (`Benchmark*`, `Fuzz*`, `Example*`, `TestMain`, and benchmark-only helpers are skipped):

- **Wall-clock comparisons:** `time.Since` or `t1.Sub(t2)` with a `time.Now()` origin compared via `<`, `<=`, `>`, `>=`, or testify `Less`/`Greater` variants, outside `synctest.Test` bubbles. Fixed-timestamp math, conditions of `for` loops with no init statement or counter post-statement, timeout guards inside polling loops, and testify `Eventually`/`Never` callbacks are skipped.
- **Memory probes:** `testing.AllocsPerRun`, `runtime.ReadMemStats`, `debug.ReadGCStats`, `debug.SetMemoryLimit`, and `growthtest.Allocs` (even inside `synctest.Test` bubbles), plus wall-clock `growthtest.Fastest`.
- **Scale drills:** `Test*` names with scale/volume words (`Bench`, `Scale`, `Stress`, `Perf`, `Soak`, `Drill`, `Volume`, `Gigabyte`, or variants such as `Scaling`) with an `os.Getenv`/`os.LookupEnv`-controlled `t.Skip*` or an outside-bubble non-polling wall-clock duration measurement, plus any `os.Getenv`/`os.LookupEnv`-controlled `t.Skip*` whose variable name contains a scale/volume keyword (`VOLUME`, `GIGABYTE`, `SCALE`, `STRESS`, `PERF`, `SOAK`, `DRILL`, `HEAVY`, `MILLION`).
- **Large loops, SQL generators, and sparse files:** `for` and `range` loops of 1000+ iterations, SQL `generate_series` or `WITH RECURSIVE` generators of 1000+ rows, and `(*os.File).Truncate` calls of 16 MiB or larger. Explicit byte/buffer names, powers of two or shifts up to 65536 (unless named as a row/item count), and larger shifts/powers of two whose body writes bytes are skipped.

For non-Go test files (TypeScript/JavaScript, Python, Rust, and Swift), pin `"go:go.kenn.io/kit/cmd/kennlint"` in `mise.toml` and run `kennlint benchfiles [path ...]` in CI and `prek.toml` hooks instead of duplicating per-repo checker scripts. A directory walk skips `.git`, `.worktrees`, `.claude`, `.t3`, `node_modules`, `.venv`, `venv`, `target`, `.build`, `vendor`, `dist`, `build`, and `__pycache__`; name a directory or file explicitly to scan it. Suppress a verified exception with `// kennlint:ignore benchtest: <reason>` (or `# kennlint:ignore benchtest: <reason>` in Python).

When an external engine ceiling forces a large Go fixture (for example, an integration test crossing a hardcoded index parameter limit), suppress the line with `//nolint:kennlint // benchtest: <reason>`. Repositories with an existing backlog can set `benchtest.enabled: false` temporarily while burning it down.

## Adopting a repository

1. Add the plugin to `.custom-gcl.yml` (create the file if the repository does
   not already build a custom golangci-lint):

   ```yaml
   version: v2.16.0
   plugins:
     - module: "go.kenn.io/kit"
       import: "go.kenn.io/kit/lint/gclplugin"
       version: "<kit version from go.mod>"
   ```

   The kit version should match the one already required by `go.mod` so the
   custom build resolves the same module graph. Repositories that already use
   the nilaway plugin keep it in the same list.

2. Write the overlay, `.golangci.overlay.yml`, with the repository's own
   additions: `importas` aliases, extra `forbidigo` patterns, exclusion rules
   for known carve-outs. To adopt suppression checks, enable `kennnolint` in the overlay:

   ```yaml
   linters:
     enable:
       - kennnolint
   ```

   Add rule labels and reasons to existing exceptions, for example
   `//nolint:kennlint // deadlinetest: deadline expiry is the asserted result`.
   Existing deadline suppressions remain valid on a plugin upgrade;
   `kennnolint` requires their labels once enabled. Consumer adoption fixes
   the widened findings or gives each exception a reason before enabling
   `kennnolint`. Repositories with a backlog can keep `deadlinetest` in the
   `kennlint` plugin's `disable` settings while they work through it.

3. Render and commit the configuration:

   ```sh
   go run go.kenn.io/kit/cmd/kennlint@<kit version> config
   ```

4. Build the custom binary with a [mise](https://mise.jdx.dev) task and run it.
   Add the task to `mise.toml`:

   ```toml
   [tasks.custom-gcl]
   description = "Build golangci-lint with the plugins in .custom-gcl.yml"
   tools = { "go:go.kenn.io/fastgcl" = "v0.0.6" }
   run = "fastgcl -name custom-gcl"
   ```

   Then lock fastgcl, commit `mise.lock`, and build:

   ```sh
   mise lock
   mise run custom-gcl
   ./custom-gcl run ./...
   ```

   [fastgcl](https://github.com/kenn-io/fastgcl) builds golangci-lint with the
   same linters and a faster engine. Each release supports one golangci-lint
   version, which has to match `version` in `.custom-gcl.yml`.

   Add `custom-gcl` to `.gitignore`.

5. Wire the two commands into the repository's lint target and git
   hooks, and add a drift check to CI:

   ```sh
   go run go.kenn.io/kit/cmd/kennlint@<kit version> config -check
   ```

   The kit repository's `Makefile` and `prek.toml` are a working example.

6. Check Markdown metadata alongside the Go policy:

   ```sh
   go run go.kenn.io/kit/cmd/kennlint@<kit version> frontmatter
   ```

   Follow the [docs profile and autofix guide](adopting-docs.md) for metadata requirements.

   Add `frontmatter` to the lint target and a Markdown pre-commit hook.
   On pull requests, also run:

   ```sh
   go run go.kenn.io/kit/cmd/kennlint@<kit version> frontmatter -changed "$FRONTMATTER_BASE"
   ```

   Set `FRONTMATTER_BASE` to the actual pull request base commit (for GitHub
   Actions, `github.event.pull_request.base.sha`) and use a checkout with full
   history. A meaningful edit to an existing file must set `generated.at` to a
   later time, including edits within the same day; `-fix` never bumps it. New files only need valid metadata.
   Deletions are skipped. Findings print as `path: problem` on stderr and return a
   nonzero exit status; success prints a short summary.

## Repeating changed tests on pull requests

`kennlint stress -base REF` finds the top-level `Test*` functions added or edited since REF and runs only those up to 30 times, in shuffled order and under the race detector, so a flaky test fails on the pull request that adds or edits it instead of later on main. Each run is a fresh process. `-cap` (default 10 minutes) is the time budget for those runs: every package runs at least once, changed tests in the same package run together, so one slow test means fewer runs for all of them, and the log says how many. Building the test binaries comes on top of the cap, so set the job's timeout above it.

```yaml
stress:
  if: github.event_name == 'pull_request'
  runs-on: ubuntu-latest
  timeout-minutes: 20
  steps:
    - uses: actions/checkout@v7.0.1
      with:
        persist-credentials: false
        fetch-depth: 0
    - uses: actions/setup-go@v7.1.0
      with:
        go-version-file: go.mod
    - env:
        STRESS_BASE: HEAD^1
      run: go run go.kenn.io/kit/cmd/kennlint@<kit version> stress -base "$STRESS_BASE"
```

Give the job the same setup as your Go test job, including the services, fixtures, and environment variables your tests need; a test that skips without them passes the job. Set build tags and other build flags through `GOFLAGS`, such as `GOFLAGS=-tags=integration`.

Only committed changes are selected. A test moved to another file counts as added.

A change outside a `Test*` function, such as to a helper or a test table, selects nothing. Testify suite methods and tests that don't build on the runner's platform aren't run.

## Overlay semantics

`kennlint config` merges the overlay into the canonical configuration
recursively:

- Mapping keys present in both are merged; keys only in the overlay are added.
- Lists are appended, skipping items the canonical list already contains. This
  is how `linters.enable`, `forbidigo.forbid`, `importas.alias`, and
  `exclusions.rules` grow per repository.
- Scalars in the overlay replace the canonical value, for example
  `run.timeout`.
- `linters.disable` and `formatters.disable` in the overlay remove those names
  from the rendered `enable` lists and are not emitted themselves. Use them for
  a documented backlog, not as a permanent opt-out.

Plugin settings live under `linters.settings.custom.kennlint.settings`:

```yaml
linters:
  settings:
    custom:
      kennlint:
        settings:
          enable: [errcollapse]     # opt-in analyzers to run
          disable: [nohttpmux]      # analyzers to leave out
          errtext:
            include-tests: true     # also report err.Error() matching in tests
```

## Adding a guard with a baseline

Enable the guard in the repository overlay and set its top-level `baseline`
to a path relative to the overlay. For example, this overlay adopts the
strict wall-clock checks:

```yaml
baseline: .lint-baseline.yml
linters:
  settings:
    custom:
      kennlint:
        settings:
          sleeptest:
            tickers: true
          deadlinetest:
            all-budgets: true
```

`tickers` checks blocking channel receives and ranges on `time.Tick` and
`time.NewTicker`, including variables initialized once and never reassigned or
address-taken. Constructing or stopping a ticker alone is fine, as is checking
one in a nonblocking select. A reassigned variable or channel passed through
another function is not reported.

`all-budgets` checks the context deadline and timeout constructors (including
their Cause forms), `time.After`, `time.NewTimer`, `time.AfterFunc` and the
testify Eventually, EventuallyWithT and Never families, including methods and
formatted variants. Variables and absolute deadlines count too, while
already-expired timers (`<= 0` constant durations, `time.Time{}`, and past
`time.Now().Add` offsets) are exempt. The existing checks of positive constant
named budgets and `time.Now().Add` also cover waits of a second or more.
A constant limit of 30s or more only stops a hung test, so it passes.
Strict mode also checks plain `=` assignments to package-level duration
variables with the same budget names.
In this mode `deadlinetest` includes source files in test helper packages named
`testutil` or ending in `test`. Both options default to false, and
`sleeptest.eventually` remains independent. A test can wait for a signal, use
a fake clock it advances, or run its timed code in a `synctest.Test` bubble.

### Generate the initial entries

Run these commands from the repository root with the matching `kennlint`
and custom golangci-lint binaries. Keep the temporary config in the root so
golangci-lint resolves paths from the same directory. Collect the entire
repository with relative output paths, no path prefix and no new-code filter.

```sh
kennlint config -no-baseline -out .golangci.raw.yml
./custom-gcl run -c .golangci.raw.yml --uniq-by-line=false \
  --max-issues-per-linter=0 --max-same-issues=0 --issues-exit-code=0 \
  --output.json.path=findings.json ./...
kennlint baseline generate -rule kennlint/deadlinetest findings.json
kennlint baseline generate -rule kennlint/sleeptest findings.json
kennlint config
```

Use `-file PATH` on baseline commands when the overlay selects a file other
than `.lint-baseline.yml`. Commit the overlay, baseline and rendered config.
The raw config and JSON report are temporary. A scanner error must stop the
job before it consumes the report.

The baseline is a YAML mapping from rule IDs to lists. Use a golangci linter
name, `linter/analyzer` for messages prefixed with `analyzer: `, or
`external/name` for a separate check. Every entry covers one occurrence.
Paths and optional diagnostic text and source lines are exact strings.
Line numbers can move without invalidating an entry. In a file that can
contain several violations, the generator keeps the diagnostic and reported
source line. A file-level guard can use just the path.

```yaml
kennlint/deadlinetest:
  - path: worker/queue_test.go
    source: '    <-time.After(time.Minute)'
external/style:
  - path: web/example.css
```

### Check the baseline in CI

Run the usual `kennlint config -check` and `./custom-gcl run ./...`.
Also collect a fresh raw report with the commands above, then run:

```sh
kennlint baseline check findings.json
```

The check compares counts for every rule in the baseline. A second identical
finding fails even when golangci's rendered exclusion matches both. A stale
entry fails with its rule, path and selectors. Delete that occurrence, render
the config again, and commit both changes with the cleanup. Keep the rule
with an empty list (`[]`) after removing its last entry.

Running `baseline check` requires a second golangci-lint pass using the
`-no-baseline` config so existing violations appear in `findings.json`.

On pull requests, also compare against the baseline at the merge base.
This rejects any increase in an existing guard's entry count (and rejects
deleting an adopted rule's empty list) while allowing the first list for a
new guard and allowing selector updates after re-indentation, file renames,
or reworded diagnostics. Use an empty mapping (`{}`) as the previous file
for the first adoption.

```sh
git show "$(git merge-base HEAD origin/main):.lint-baseline.yml" > previous.yml
kennlint baseline check -previous previous.yml findings.json
```

When re-indentation, a rename, or an upgraded linter changes existing
selectors without adding violations, refresh that rule's entries and
regenerate `.golangci.yml`:

```sh
kennlint baseline generate -refresh -rule kennlint/deadlinetest findings.json
kennlint config
```

A grep or frontend check can emit a second report in the same JSON shape.
Supply all reports to one check, for example
`kennlint baseline check findings.json style.json`. The external report
lists each occurrence, including existing ones, and emits an empty
`Issues` array on a clean run. For a file-level guard its report can be as
small as:

```json
{"Issues":[{"FromLinter":"external/style","Pos":{"Filename":"web/example.css"}}]}
```

Use `Text` and `SourceLines` to distinguish findings within a file.
Generate its initial entries with
`kennlint baseline generate -rule external/style style.json`.
External rules stay in the shared baseline and produce no golangci exclusions.

## Rolling out on a repository with a backlog

Turning the full policy on a large repository usually surfaces hundreds of
existing findings. The baseline above keeps adopted guards active across the repository. Two other rollout options are:

- **Backlog overlay.** Disable the linters with large counts in the overlay,
  file an issue listing them, and remove entries as the backlog burns down.
  This keeps CI independent of git history.
- **Only new code.** Set `issues.new-from-merge-base: origin/main` in the
  overlay so golangci-lint reports only findings introduced on the branch.
  This needs full history in CI checkouts.

Either way, suppress individual findings with `//nolint:<linter> // reason`.
For grouped kit findings, name the analyzer, for example `//nolint:kennlint // sleeptest: waits for a real process`.
For deadline findings, use `//nolint:kennlint // deadlinetest: deadline expiry is the asserted result`.
Keep `kennnolint` enabled when adopting grouped suppression checks.
Two rules that trip existing tests: `t.Context()` is already canceled inside
`t.Cleanup`, so derive `context.WithoutCancel(t.Context())` there, and helper
subprocesses started with `exec.CommandContext(t.Context(), …)` are killed at
cleanup unless they use the same uncancelled context.
The canonical `nolintlint` settings require the linter name and an explanation
and reject directives that no longer suppress anything.

## Checking SQL migration files

golangci-lint only sees Go, so migrations kept as `.sql` files need the
separate scanner:

```sh
go run go.kenn.io/kit/cmd/kennlint@<kit version> sql internal/db/migrations
```

It prints `file:line:column: message` for each `CHECK` constraint and each
`CREATE TYPE ... AS ENUM`, and exits non-zero when it finds any. Wire it into
the lint target or a pre-commit hook filtered to `*.sql`.

Every `CHECK` is reported, not only ones that spell out a value list. Range
and length checks and cross-column invariants lock a rule into the schema in
exactly the same way, and in practice most of them exist to police a set of
states. `CHECK` text inside SQL comments and string literals is ignored, so a
migration that removes a constraint can mention it in a comment. Where a set
really must live in the database, put it in a lookup table with a foreign
key.

## Running the analyzers without golangci-lint

golangci-lint cannot load an analyzer from an imported package at runtime;
its only extension points are the module plugin used here, which needs the
`golangci-lint custom` build, and Go `.so` plugins. Repositories that already
build a custom binary for nilaway pay nothing extra for the plugin.

Put `-optional` immediately after `run` to include opt-in analyzers. For example, `kennlint run -optional -errcollapse ./...` selects only that check. Without a selection every opt-in analyzer runs, and `compatmarker` then fails each package until it gets `-compatmarker.current-version`; pass the version or `-compatmarker=false`.

Without a custom binary, `kennlint run ./...` runs the default analyzers directly
through the standard `go/analysis` multichecker (including `benchtest`; pass
`-benchtest=false` to skip it), with the usual `-json`,
`-fix`, and per-analyzer flags such as `-errtext.include-tests` or
`-sleeptest.eventually` or `-testifyhelper.require-helpers`. It is useful for
repositories that cannot build a custom golangci-lint, but it does not honor
`nolint` comments or golangci path exclusions. Rolling `sleeptest` out to a repository with existing sleeps
works best through golangci-lint's `new-from-rev` so new sleeps are blocked
while the backlog is burned down.

## Measuring lint cost

`kennlint profile ./...` runs the analyzers once and prints the time each one,
prerequisites such as `buildssa` included, spent on your packages and on the
dependencies it ran on because some analyzer in the run declares facts. Pass
`-tags` to match the build tags in `.golangci.yml`, `-disable` to match the
plugin settings (for example, `-disable benchtest` when `benchtest.enabled` is
false), and `-cpuprofile` to dig into one analyzer. Times are
sequential by default so they add up; `-parallel` shows real wall time instead.
golangci-lint's `-v` output prints a coarser per-analyzer total for the whole
run.

## Changing the policy

The canonical configuration is `lint/config/golangci.yml`. Analyzers live in
`lint/<name>/` with `analysistest` fixtures under `testdata/`. Changes there
land in every repository on its next kit upgrade and `kennlint config` run, so
prefer additive changes and describe the rationale in the pull request.

## Banning tool versions in scripts

Add a mise task, and run it in CI with `mise run script-pins`:

```toml
[tasks.script-pins]
description = "Report tool versions written in scripts"
tools = { "go:go.kenn.io/kit/cmd/kennlint" = "<kit version>" }
run = "kennlint script-pins"
```

A tool version or download checksum written in a script needs its own update
rule, and without one it goes stale unnoticed. `kennlint script-pins [path ...]`
fails on each one, so tools come from `mise.toml` and `mise.lock`, which
Renovate updates. It is a separate command, so a kit upgrade does not turn it
on.

It reads the git-tracked files under each path, or the current directory:

- shell scripts (`.sh`, `.bash`, `.zsh`, or a shell `#!` line in a file without
  an extension) and PowerShell scripts (`.ps1`, `.psm1`)
- Makefiles and `.mk` files
- `run:` steps and `env:` values in YAML files under `.github` and in
  `action.yml` files
- `RUN` instructions in Dockerfiles, and `ARG` instructions that no `FROM` line
  uses
- `scripts` in `package.json`, and hook `entry` commands in `prek.toml` and
  `.pre-commit-config.yaml`

It reports:

| Pin              | Example                                                                       |
| ---------------- | ----------------------------------------------------------------------------- |
| Version variable | `TOOL_VERSION=1.4.2`, `${TOOL_VERSION:-1.4.2}`, `$toolVersion = '1.4.2'`      |
| SHA-256 checksum | `TOOL_SHA256=<64 hex digits>`, or the digits anywhere else in a command       |
| Go command       | `go run example.com/tool@v1.4.2`, `go install ...`                            |
| npm package      | `npx tool@1.4.2`, `bunx`, `npm exec`, `npm install`, `pnpm dlx`               |
| Python package   | `uvx tool==1.4.2`, `uvx tool@1.4.2`, `uv run --with ...`, `pip install ...`   |
| mise argument    | `mise exec tool@1.4.2`, `mise install ...`                                    |
| Release download | `https://github.com/o/r/releases/download/v1.4.2/...`, or a versioned archive |

A bare `version=1.4.2` counts too, except in a Makefile, where it is the version
of the project itself.

It skips `testdata`, `vendor`, and `node_modules` directories unless you name
one, or a file in it. It also skips comments, the placeholders `0.0.0` and
`1.2.3`, checksums that repeat a pattern, and `sha256:` image digests. It does
not read `uses:` lines, `with:` values, or `FROM` and `ENV` instructions.

To fix a finding, give the tool to a mise task, run `mise lock`, and commit
`mise.lock`:

```toml
[tasks.lab]
description = "Run the Kubernetes lab"
tools = { minikube = "1.39.0", kubectl = "1.38.0" }
run = "scripts/lab.sh"
```

`mise run lab` then puts the locked versions on PATH, and the script calls
`minikube` by name.

For an `ARG` in a Dockerfile, install mise in the image, copy `mise.toml` and
`mise.lock` into it, run the task with `RUN mise run <task>`, and delete the
`ARG`. For an `env:` value in a workflow, run the task in the step that reads the
value, and delete the value.

Some lines hold a version on purpose, such as an old release in a compatibility
test. Put a comment with a reason at the end of the line, or alone on the line
above:

```sh
# kennlint:ignore script-pins: upgrade test starts from this release
OLD_VERSION=1.4.0
```

For a Dockerfile `ARG`, use the line above. Docker reads a comment at the end of
the line as part of the instruction.

`package.json` has no comments. Move such a command to a shell script, with the
comment there, or to a mise task.

## Banning ad-hoc tool runners

Add a mise task, and run it in CI with `mise run tool-runners`:

```toml
[tasks.tool-runners]
description = "Report ad-hoc tool runners"
tools = { "go:go.kenn.io/kit/cmd/kennlint" = "<kit version>" }
run = "kennlint tool-runners"
```

`npx`, `uvx`, and `mise exec` choose a tool where they are called. `npx` and
`uvx` can also download it, often with no recorded version.
`kennlint tool-runners [path ...]` fails on such calls, with or without a
version, so that scripts get their tools from `mise run <task>`, `mise.toml`,
and `mise.lock`. It is a separate command, so neither a kit upgrade nor
`script-pins` turns it on.

It reads the files that `script-pins` reads, and the commands of `mise.toml`:
tasks, task templates, hooks, `watch_files`, and `deps`. It reports:

| Program | Commands                                        |
| ------- | ----------------------------------------------- |
| mise    | `mise exec`, `mise x`                           |
| npm     | `npx`, `npm exec`, `npm x`                      |
| pnpm    | `pnpm dlx`, `pnpx`                              |
| Yarn    | `yarn dlx`                                      |
| Bun     | `bunx`, `bun x`                                 |
| uv      | `uvx`, `uv tool run`, `uv run --with <package>` |
| pipx    | `pipx run`                                      |

It finds them after options and other commands, such as `kit-retry 3 5 npx tool`,
and in `$(...)`, `bash -c "..."`, and variables such as `TOOL := npx tool`. It
skips comments, quoted messages, and commands that only name a runner, such as
`command -v npx`. `mise run`, `npm run`, `bun run`, and `uv run` without `--with`
pass. `script-pins` covers `go run pkg@version`.

It does not see a command in a workflow value other than `run:` or `env:`, such
as a matrix entry. It reads a here-document only when a shell runs it. In the
value of a variable, a line or a part after `;` that starts with a runner counts
as a call, even if the value is a message.

`script-pins` and `tool-runners` exit 2 on a file that they cannot parse, and on
a path that names no tracked file.

To fix a finding, add the tool, with an exact version, to the `tools` of a mise
task that calls it by name. Run `mise lock`, and call `mise run <task>`:

```toml
[tasks.docs]
tools = { "pipx:zensical" = "0.1.8" }
run = "zensical build"
```

For a package that `package.json` already lists, add a `package.json` script
that calls the program by name, and run it with `npm run` or `bun run`.

`uv run --with <package>` adds a Python package for one run. Declare the package
in the project's dependencies or in the script's
[inline metadata](https://docs.astral.sh/uv/guides/scripts/), and use plain
`uv run`.

A call that must stay, such as a test of the runner itself, takes a comment with
a reason, on the same line or alone on the line above:

```sh
npx --version # kennlint:ignore tool-runners: checks the npm install
```

`package.json` has no comments. Move such a call to a shell script or a mise
task, with the comment there.

## Checking GitHub Actions workflows

```sh
go run go.kenn.io/kit/cmd/kennlint@<kit version> workflows
```

`kennlint workflows [path ...]` scans workflow and composite-action YAML,
defaulting to `.github`. It runs both the forbidden-trigger check and the
download retry check. `kennlint workflow-retries [path ...]` is an alias that
runs the same checks, so repositories already calling `workflow-retries` pick
up the trigger ban on upgrade; switch targets and hooks to `workflows` when
convenient. Wire it into the repository's `lint` target and a pre-commit hook
filtered to `^\.github/.*\.ya?ml$`.

### Forbidden triggers

Every workflow `on:` definition is checked for `pull_request_target`, which runs
in the base repository context with elevated permissions and secret access
against untrusted pull request inputs. All valid `on:` forms are checked: scalar
(`on: pull_request_target`), sequence (`on: [push, pull_request_target]`),
mapping (`on: { pull_request_target: ... }`), quoted keys (`"on"` and `'on'`),
and YAML anchors and aliases. Case and whitespace variants, merge keys (`<<`),
and multi-document YAML are checked as well. The ban is unconditional; use
`pull_request` instead. Non-workflow YAML documents (including action metadata
and any YAML without a top-level `jobs` mapping) are ignored, as are mentions
in comments, job names, or `run:` scripts.

### Retrying workflow downloads

Both `kennlint workflows` and `kennlint workflow-retries` check Bash and sh
`run:` steps. Steps without an explicit shell are checked as Bash on every
runner, even though Windows runs them in PowerShell. Steps that don't parse as
Bash are skipped.
`kit-retry` and `kit-download` only run under Bash, so Windows steps that call
them need `shell: bash`. Set `shell: pwsh` on PowerShell-only steps to skip them.
Every `curl` or `wget` call must use `kit-download`.
Package installers must run under `kit-retry`, including APT, Go, npm, pnpm,
yarn, bun, pip, Docker pulls, apk, brew, cargo, pipx, and dnf.
A bare `yarn`, with only options, counts as an install.
Findings point at the command in `run: |` blocks and single-line plain values,
and at the `run:` key otherwise.
It also reports a step that uses a third-party action known to download a
tool without retrying, unless the step sets the input that makes the action use
an installed tool instead. The list holds `jdx/jactionlint`, whose bypass input
is `executable`. Install the tool with `kit-download URL DEST SHA256`, then pass
its path.
The check does not follow other launchers (`timeout`, `xargs`, `bash -c`, or
value-taking options of `sudo`, `env`, and `exec`), and does not flag unlisted
commands that fetch, such as `docker run`, `go run module@version`, or
`go mod tidy`, or installers outside the list, such as `gem`, `uv`, or `choco`.

Add the action after checkout to put both commands on PATH. Copy the action
into your repository, or reference the Kit action at a pinned commit.

```yaml
- uses: ./.github/actions/kit-retry
- shell: bash
  run: |
    kit-download https://example.com/tool.tgz tool.tgz
    kit-retry 3 5 sudo apt-get -o APT::Update::Error-Mode=any update
    kit-retry 3 5 sudo apt-get install -y tool
```

`kit-retry ATTEMPTS BASE_DELAY COMMAND [ARG...]` waits BASE_DELAY seconds,
then twice that delay, between attempts. The example makes three attempts
with waits of five and ten seconds. APT's error mode makes a failed mirror
fetch return an error; plain `apt-get update` can exit successfully.

`kit-download URL DEST [SHA256]` replaces DEST only after a successful download
and removes its temporary file on failure. With SHA256, a download whose bytes
have another digest fails and is retried. It makes five attempts with waits of
10, 20, 30, and 40 seconds, a 30-second connection timeout, and a low-speed
timeout. Each attempt requests URL again. GitHub release downloads redirect to a
signed URL that expires, github.com can hand out a redirect that has already
expired, and the CDN then answers with status 618 until a fresh redirect
arrives, which can take a minute or more.
For `curl | sh` installers, download a file first, then run it. Downloads with
authentication headers need a custom download command with an allow comment.
Put `# workflowretry: allow <reason>` on the line where the command starts,
or alone on the line above. Local readiness probes that already poll can use it.
On Windows, `shell: bash` is the tested path for the action's PATH setup.
