# Embedlocal invariants

- Keep this package free of native inference dependencies so discovery callers can use it without loading a model.
- GPU installation runs the verified executable's `--probe-gpu` in a bounded child; never load GPU drivers or inference DLLs in the installing app. Derive the pack choice locally, verify the release archive and every extracted file, then publish `packs/selected.json` atomically. The server does not download packs. Keep one existing download approval and include the runtime allowance before fresh Windows amd64 bundle downloads; exact progress follows the hardware probe. Completed installations work offline.
- Keep the `search-by-meaning` marker exactly `yes\n`; older readers accept only those bytes.
