# clock Instructions

## Invariants

- Builds without the `screenshots` tag must not read the environment in
  `FromScreenshotsEnv` or contain any other way to fix the time. Keep the
  override in `screenshots.go` and the plain variant in `screenshots_off.go`.
- `Fixed` and `ParseFixed` return times in UTC, so captures print the same
  time on every host.
- `screenshots_test.go` runs only with `-tags screenshots`; CI runs it in a
  separate step.
