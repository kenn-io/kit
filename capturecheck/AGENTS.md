# capturecheck Instructions

## Invariants

- `VerifyPNG` documents its exact metadata policy: every `tIME` chunk, and
  `tEXt`, `zTXt`, or `iTXt` keywords equal to `Creation Time` or starting with
  `date:`, compared without regard to ASCII case. Change the doc comment and
  the tests with the policy.
- A structural problem stops `VerifyPNG` and is the only error it reports;
  metadata problems are collected so one run lists them all.
- `ApplyEnv` compares names without regard to case only on Windows.
- `VerifyPNG` checks the chunk layout the PNG specification requires (13-byte
  `IHDR` first, one run of consecutive `IDAT` chunks with at least one
  non-empty, empty `IEND` last) but does not decode image data.
- `VerifyPNGDir` and `AssertDirsIdentical` resolve a symbolic-link root and
  reject a root that is not a directory. `WalkDir` alone does not descend such
  a root, so the check would pass without reading anything.
