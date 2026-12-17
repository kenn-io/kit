# capturecheck Instructions

## Invariants

- `VerifyPNG` documents its exact metadata policy: every `tIME` chunk, and
  `tEXt`, `zTXt`, or `iTXt` keywords equal to `Creation Time` or starting with
  `date:`, compared without regard to ASCII case. Change the doc comment and
  the tests with the policy.
- A structural problem stops `VerifyPNG` and is the only error it reports;
  metadata problems are collected so one run lists them all.
- `ApplyEnv` compares names without regard to case only on Windows.
