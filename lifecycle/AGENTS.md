# lifecycle Instructions

## Scope

`lifecycle/` runs the start and stop hooks of an fx application and owns its
background goroutines. fx builds the dependency graph; this package replaces
`fx.Lifecycle` and `fx.Shutdowner` through `fx.Decorate` and never calls fx's
own `Start`, `Stop`, or `Run`. Signal handling, readiness records, shutdown
deadlines, and what each hook does belong to the caller.

## Invariants

- Several applications import this package, so the exported API and its
  behavior are a contract. Do not change either without the owner's decision.
- Import only the standard library, `go.uber.org/fx`, `go.uber.org/fx/fxevent`,
  and `go.uber.org/dig`. Never import another kit package.
- Hooks run one at a time on the caller's goroutine. `App.running` holds one
  token while hooks run, so no stop hook runs beside a start hook. Keep it a
  channel: a goroutine waiting on a mutex is not durably blocked under
  `testing/synctest`, and the tests wait for a `Stop` that is blocked behind a
  start hook.
- `Start` and `Stop` return only when no hook is running. Never move a hook to
  another goroutine to honor a deadline.
- `New` runs the stop hooks registered so far when a constructor or invoked
  function fails, and returns that failure as its own error value through
  `dig.RootCause`, without fx's dependency path. `OneShot` returns the
  function's error the same way, because callers match on error identity.
- A failed or canceled start runs every registered stop hook, including hooks
  registered after the start hook that failed.
- Stop hooks run newest first, each at most once. When the deadline passes,
  the running hook is waited for, the hooks after it do not run, and the error
  says how many were skipped. Those hooks would close what the unfinished hook
  may still be using. That `Stop` is final: every later `Stop` returns the
  same error and runs nothing. A `Stop` whose context ended before it ran any
  hook is not final, and a later `Stop` runs the hooks.
- A stop run after a failure or at shutdown uses
  `context.WithoutCancel(ctx)` with the fx stop timeout, because the stop must
  outlive the cancellation that began it.
- No start hook begins once shutdown is requested or `Stop` has been called.
  `Stop` records the call before it waits for a running start hook. In `Run`,
  a shutdown requested before startup finishes is a clean exit.
- Never install a signal handler. The caller cancels the context it passes.
- `Workers` never cancels a worker's context. `Attach` registers `Wait` as its
  stop hook, so the application's cancel hook must be registered after
  `Attach` to run before the workers are joined.
- `Workers.Wait` refuses new workers, drops held ones, and names the workers
  still running when its context ends.
- Update the package documentation when a guarantee or a caller obligation
  changes. It lists what an application must do for the guarantees to hold.

## Tests

- Use `testing/synctest` for every test that waits on a goroutine or a
  deadline. Do not sleep or poll.
