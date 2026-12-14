# Lint Package Instructions

## Scope

`lint/` owns the shared Go lint policy for kenn-io repositories:

- `lint/config/golangci.yml` is the canonical golangci-lint configuration and
  `lint/config` merges a repository overlay into it.
- `lint/<name>/` packages are `go/analysis` analyzers; `lint.Analyzers()` is
  the default list. New opt-in checks belong in `lint.OptionalAnalyzers()`.
- `lint/sqlcheck` also exposes `Scan` for raw SQL; `kennlint sql` uses it on
  `.sql` files because golangci-lint only analyzes Go. It reports every
  `CHECK` constraint and `CREATE TYPE ... AS ENUM` outside comments and string
  literals; do not add shape-based exemptions, the policy is that validation
  rules do not live in the schema.
- `lint/gclplugin` registers the analyzers as the `kennlint` golangci-lint
  module plugin.
- `cmd/kennlint` runs analyzers, renders or checks configuration, and checks
  GitHub Actions workflow YAML with `kennlint workflows` (and its
  `workflow-retries` alias), forbidding `pull_request_target` triggers via
  `lint/workflow` and reporting downloads or third-party actions missing retries
  via `lint/workflowretry`. Its `frontmatter`
  command checks git-tracked Markdown metadata against the Kenn OKF profile.
  Fixes fill only absent fields, preserve bodies, and never bump
  timestamps. Meaningful edits require a changed
  timestamp against the merge base; formatting-only edits do not.

See `docs/adopting-kennlint.md` for the consumer workflow.

## Invariants

- Every analyzer is type-aware through `go/analysis` and proves its behavior
  with `analysistest` fixtures under `testdata/`, including negative cases.
  Do not replace an analyzer with text matching.
- Analyzers report only in the file kinds they document (test files for
  `benchtest`, `sleeptest`, `deadlinetest`, and `testifyhelper` helper
  recommendations, all Go files for `testifyhelper` canonical names, plus
  `testutil` and `*test` helper packages for `sleeptest` unless
  `helper-packages` is off and always for `cleanuporder`; non-test files for `nohttpmux`, `errtext` unless
  `include-tests` is set). Path policy beyond that belongs in golangci
  exclusions, not in analyzer code.
- `benchtest`, `sleeptest`, and `deadlinetest` share one bubble detector
  (`lint/internal/bubble`): a bubble is the body of the function passed to
  `synctest.Test`, resolved by position for inline literals and by type object
  for functions passed by name. Helpers called from a bubble are reported on
  purpose; the fixture documents that limitation. `benchtest` checks only
  `func Test*(t *testing.T)` bodies in `*_test.go` files (never `Benchmark*`,
  `Fuzz*`, `Example*`, `TestMain`, or standalone helpers); `synctest.Test`
  bubbles exempt only wall-clock duration checks, not memory probes, env-gated
  drills, or large-N loops and SQL generators.
  `sleeptest`'s testify `Eventually` check stays off by default; consumers opt
  in per repository. `deadlinetest` checks testify `waitFor` budgets by default,
  but reports `Never` and `Neverf` only for zero or negative budgets by default.
  Strict wall-clock settings are opt-in. With `deadlinetest.all-budgets`,
  constant limits of 30s or more pass, since they only stop a hung test,
  assignments to package-level duration variables with budget names are
  checked, and test helper package sources are checked too. With `sleeptest.tickers`, a receive or
  range on a real ticker is checked.
- `deadlinetest` checks duration fields and same-module parameters whose names
  have timeout, deadline, budget, or wait as a camelCase word, plus
  standalone `time.Now().Add` deadlines. Same-module helper calls from test
  files are covered; helper package source files are skipped by default.
  Intervals, ticks, and delays are cadences: a short one speeds a test up
  and cannot fail it, so they stay out of the vocabulary.
  `kennnolint` requires grouped kit suppressions to name their rules and reason.
- An analyzer that declares facts runs, with everything it requires, on every
  dependency: the standard library and third-party modules included. Fact
  analyzers must not require `buildssa` or other heavy passes; build what
  they need lazily, only in packages that can export a fact, as
  `sqlownership`'s `sqlscanners` does. `TestAnalyzersBuildSSAOnlyForLintedPackages`
  guards this, `BenchmarkAnalyzers` tracks per-analyzer cost on kit, and
  `kennlint profile` splits a consumer's run between its packages and its
  dependencies.
- `sqlscanners` builds SSA only for packages declaring an exported function
  with a parameter that can receive rows (`mayHoldRows`): a row type, a type
  converted from one, or any interface with `Err() error` except
  `context.Context`. Do not narrow interfaces by their other methods; a
  defined row type can add any method.
- Diagnostic strings are asserted in fixture `// want` comments; change both
  together.
- `errcollapse` and `logdrop` report only an error the function really
  drops. `errcollapse` leaves nil error results to `nilerr`. `logdrop` covers
  the logged errors `nilerr` skips, and only in a function that has an error
  result. Do not widen either to an exit after which the error can still be
  read: a variable that outlives its loop, a named result, or a variable a
  closure reads.
- `cleanuporder` orders teardown within one function body (skipping mutually
  exclusive `if`/`else`, `switch`, and `select` arms, and leaving `defer`s
  unordered among themselves because derived handles such as `cmd.StdinPipe()`
  may close after the parent process stops) and follows uses through
  assignments, field stores, sends, goroutines, and WaitGroup tasks, per value
  of a variable. Cleanup closures read captured variables at teardown. Method
  values and arguments bind at registration. Struct copies retain shared
  references but do not see later field replacements. Track setup method
  receivers and arguments when the method registers cleanup. Ordinary method
  calls consume their arguments except for channels and background tasks.
  The `registersCleanup` fact marks helpers that call `Cleanup` on a testing
  value. Calling only `TempDir` does not qualify. Methods from package
  `testing` such as `Setenv` are not helpers.
- Baseline entries match one occurrence each. Render literal selectors as
  anchored regexes and check counts against a complete, unsuppressed report.
  Keep an empty list for an adopted rule after its last entry is removed.
- The canonical configuration must stay valid for the golangci-lint version in
  the kit `Makefile`, and `kennlint config` must render it without warnings.
  Adding a linter to the canonical config affects every consuming repository;
  measure the finding count on at least two consumers before adding one.
- Kit itself lints clean with the rendered configuration.
  Keep `deadlinetest` in the `kennlint` group. Keep `benchtest.enabled: false`
  in the canonical config and enable `benchtest.enabled: true` and `kennnolint`
  through kit's overlay while consumers adopt them.
- `testifyhelper` requires canonical `assert` and `require` import and helper
  names. Requiring local helpers is opt-in through `require-helpers`, off
  by default for both libraries. Parent scopes retain package calls when local helpers would shadow
  package access in nested functions. Suggested fixes preserve object identity.
- `lint/workflow` forbids `pull_request_target` triggers across scalar,
  sequence, and mapping `on:` forms (including quoted keys, case and whitespace
  variants, YAML anchors and aliases, merge keys, and multi-document YAML)
  without an opt-out. It skips YAML documents without a top-level `jobs`
  mapping (including action metadata files).
