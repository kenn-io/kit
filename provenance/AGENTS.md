# Provenance invariants

- Never substitute source time for build time.
- Keep the full commit hash in the record and check.
- Keep release-channel policy in consumers, not Kit.
- Check the whole caller-supplied record, including both timestamps; equal build and source times are valid. A new `Info` field joins the field comparison in `Check`.
- Require an explicit distribution expectation and a supported record schema version.
