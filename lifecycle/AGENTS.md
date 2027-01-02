# lifecycle Instructions

## Scope

`lifecycle/` runs the start and stop hooks of an fx application, owns its
background goroutines, and reports the state of each one. fx builds the
dependency graph; this package replaces `fx.Lifecycle` and `fx.Shutdowner`
through `fx.Decorate` and never calls fx's own `Start`, `Stop`, or `Run`.
Signal handling, readiness records, shutdown deadlines, and what each hook
does belong to the caller.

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
- When the stop that `New`, `Start`, `Run`, or `OneShot` runs after a failure
  reports an error, they return an `*UnwindError` with the failure in `Cause`
  and the stop's error in `Unwind`. Never join the two into one error: a
  cause can itself be a join, so a caller could not tell a failed release from
  the failure that began it. Keep `Error` and `Unwrap() []error` matching what
  `errors.Join(cause, unwind)` gives, because released callers read both.
- A failed or canceled start runs every registered stop hook, including hooks
  registered after the start hook that failed.
- Stop hooks run newest first, each at most once. When the deadline passes,
  the running hook is waited for, the hooks after it do not run, and the error
  says how many were skipped. Those hooks would close what the unfinished hook
  may still be using. A `Stop` that ran a hook, ran out of time, and returns an
  error is final, even when the unfinished hook was the last one: every later
  `Stop` runs nothing and returns an error that wraps the first one, so a
  retry never reports success. A `Stop` whose context ended before it ran any
  hook is not final, and a later `Stop` runs the hooks.
- A `Stop` that finds no stop hook left to run returns what the hooks reported
  when they ran. Every caller learns how the stop went, whichever call ran the
  hooks. `Run` and `Start` depend on this when another caller's `Stop` ran the
  hooks before their own.
- A stop that ended with hooks unfinished returns an error that matches
  `ErrStopUnfinished`: a hook had not returned in time, or hooks did not run.
  The error of the `New`, `Start`, `Run`, or `OneShot` that ran that stop
  matches it too. A stop whose hooks all ran in time never matches it, even
  when they failed. Hosts react to this error, so keep both directions.
- A stop run after a failure or at shutdown uses
  `context.WithoutCancel(ctx)` with the fx stop timeout, because the stop must
  outlive the cancellation that began it.
- Each start hook's context carries a `stopBudget` holding the application's
  stop timeout. An application built or started under that context unwinds
  within what the budget has left, and the time its unwinding takes is taken
  from the budget. When the hook returns an error, the application that ran
  the hook unwinds within what is left, so a nested build and the application
  around it share one stop timeout. Unwindings under one budget that overlap
  share it by the clock: the time they take together is taken once, and one
  that begins while another runs gets what is left at that moment. A hook
  that returns no error releases its budget. An ordinary deadline on a
  context never limits an unwinding, and `Stop` is limited only by the context
  it is given.
- A start hook that returns an error matching `ErrStopUnfinished` makes the
  application final, as a `Stop` that ran out of time does: no stop hook runs,
  then or later, because the hooks would release what the unfinished work may
  still be using. `Start` and `Run` return that error even when a stop was
  asked for during the start. No start hook begins after it either, also in
  another `Start` that takes the hooks before the first one's `Stop`: nothing
  could stop what that hook started.
- No start hook begins once shutdown is requested or `Stop` has been called.
  `Stop` records the call before it waits for a running start hook. A `Start`
  that has not returned when `Stop` is called, or is called later, runs the
  stop hooks and returns an error, even when its last start hook had begun:
  that `Stop` may have run out of time while it waited.
- A stop is asked for when the context ends, a component requests shutdown, or
  `Stop` is called. `Run` returns once a stop is asked for, and returns what
  the stop hooks reported. When the first shutdown request passed a non-zero
  `fx.ExitCode`, `Run` returns an `*ExitError` with that code (wrapped as the
  `Cause` of an `*UnwindError` when stopping also fails). Never let `Run` keep
  waiting after a `Stop`: the application holds nothing by then.
- In `Run`, a stop asked for before startup finishes cancels the context of
  the start hook that is running, because that hook may wait for its context
  while `Stop` waits for the hook. It is a clean exit, whatever the hook
  returns, unless the hook's error matches `ErrStopUnfinished`. `Run` then
  returns what the stop hooks reported, wrapped with `*ExitError` if the first
  shutdown request passed a non-zero `fx.ExitCode`. `Run` reads
  each request itself to decide that. The hook returns its own error, and the
  goroutine that cancels the start may not have run yet.
- Never install a signal handler. The caller cancels the context it passes.
- `Workers` never cancels a worker's context. `Attach` registers `Wait` as its
  stop hook, so the application's cancel hook must be registered after
  `Attach` to run before the workers are joined.
- `Workers.Wait` refuses new workers, records the pending ones as cancelled
  without running them, and names the workers in `Workers.live` when its
  context ends. A worker is live from its launch until it is released. Every
  worker `Snapshot` reports as running is live: set both under `Workers.mu`.
- A worker ends in this order: its record is set, its `Finished` is called,
  its failure is logged, and it is released. The record comes first so that a
  slow log write or `Finished` never leaves `Snapshot` reporting an ended
  worker as running. The release comes last, and `Failure` is closed with it,
  so `Wait` and `Failure` never signal before the failure is written to the
  log. A worker with no `Finished` and no failure is released in the step that
  sets its record. Any other worker can be named by `Wait` after its record is
  final, until it is released.
- Never call `Finished` while holding `Workers.mu`. It reads `Snapshot` and may
  add workers. It is called exactly once for each worker `Add` accepted. A
  panic in it is recovered and logged.
- Call `Finished` only on a goroutine of a live worker, never on the caller of
  `Wait`. A worker that never ran gets a goroutine for the call. A `Finished`
  on the caller's goroutine would escape a second `Wait`, ignore the deadline,
  and take the other workers' calls with it when it exits that goroutine.
- `Workers` records a failed worker and imposes no policy. It never stops the
  other workers, the application, or the process. `Failure` and `Err` expose
  the first failure so the application can decide.
- A worker's panic is recovered, recorded as a `*PanicError`, and logged with
  its stack. The accounting that lets `Wait` return runs in a deferred call,
  so a worker that panics or calls `runtime.Goexit` is still joined.
- `Snapshot` keeps one entry for each name, plus one for each further worker
  running under a name that is already running. Adding a name again replaces
  its finished or pending entry, so the snapshot stays bounded for a fixed set
  of names. A worker added with `Worker.Transient` has its entry removed when
  it ends, so names used once do not accumulate.
- Changes to `Workers` are additive. `NewWorkers`, `Hold`, `Go`, `GoErr`,
  `Add`, `Attach`, and `Wait` keep their signatures and behavior. A new
  per-worker setting is a field of `Worker`.
- Retry policies and idle or parking helpers for polling workers stay out of
  this package. An application builds them on top of `Workers`.
- Update the package documentation when a guarantee or a caller obligation
  changes. It lists what an application must do for the guarantees to hold.

## Tests

- Use `testing/synctest` for every test that waits on a goroutine or a
  deadline. Do not sleep or poll.
