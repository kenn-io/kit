# Embedlocal invariants

- Keep this package free of native inference dependencies so discovery callers can use it without loading a model.
- Keep the `search-by-meaning` marker exactly `yes\n`; older readers accept only those bytes.
- `Version` is `"2"` for any-GGUF multi-model servers; discovery never reuses older `"1"` servers.
- Treat an unanswered record as no server if the owner lock was free and a second lookup reports only unreachable records. Leave the record on disk.
- Report optional GPU pack outcomes through `Installation.GPUPack` even when the base installation succeeds. Offline source errors and cancellation still fail the installation.
- Use `DataDir/hf` for server starts unless `LLAMA_CACHE`, `HF_HUB_CACHE`, `HUGGINGFACE_HUB_CACHE`, or `HF_HOME` selects a folder.
- Retain referenced search and image chat GGUF snapshots from the default cache before install checks and startup, including models named only in requests.
- Rename `DataDir/not-search` when `hasPooling` can recognize more models so it rechecks files it previously rejected.
- Download into the default cache first so older servers can read the model, then retain it and verify it in `DataDir/hf` unless a folder override applies.
- Pass `Granite30MModel` explicitly in Kenn apps.
- `Install` prefetches the built-in default text model (`embedassets.DefaultTextHFRef`) when `InstallOptions.Model` is empty, a `nomic-embed-text*` alias, or that reference, by running the installed `kennembed --resolve-model <ref>` subprocess under the caller's context, also prefetching the explicitly selected `VisionModel` or `OCRModel` and models in the `textinfo.go` table with their known download sizes, and skipping other models, `LLAMA_ARG_OFFLINE` offline installs, and `SourceDir` installs. It checks `--resolve-model <ref> --offline` first so already-cached installs stay offline, and confirms with `Confirm` before any network download. Other Hugging Face references are not prefetched: llama.cpp's download plan has no file sizes, so `Confirm` could not be told their size; they download on first use. `Inspect` counts a model exactly when `Install` would confirm it, except that a model check that times out counts the model as missing. Exit status 2 from the check is a kennembed usage or config error, which both return.
- When updating Kennembed, match `OCRRevision` and `ocrModelDownloadBytes` to the pinned reader and projector in its `embedserver/reader.go`.
- Set `Status.Installed` when `Inspect` finds a usable server and the required model files, even if an upgrade is available.
  Keep content verification in `Install`.
- The `nomic-embed-text*` aliases always mean the built-in nomic model. `Options.DefaultModel` (kennembed `--model`) sets what a request with no model gets and must never change what a named model resolves to. When it is set, `Endpoint` refuses a running server whose `/v1/models` `default` differs, and skips Ollama unless the default is nomic.
- Use `--` for kennembed's long flags (Cobra): `--data-dir`, `--model`, `--resolve-model`, and `--offline`. Pass `--listen` only for `Options.EphemeralPort` because it overrides the user's configured address.
- Keep `textinfo.go` as the list of prefetched and offered models; Nomic is lookup-only. `CPUDefaultModel` is Granite 30M and `GPUDefaultModel` is EmbeddingGemma 300M; these recommendations do not change the Nomic aliases or empty-model default.
- On a first turn-on with no index or chosen model, call `RecommendedTextModel`, show its `Title` and `DownloadBytes`, and pass its `Name` to `Install`, `Endpoint`, and each request. Kit's lab timings put EmbeddingGemma on the GPU ahead of Granite on one CPU core. `DownloadBytes` covers the model only; with a ready bundle, `Install` confirms the model and GPU pack together, and with a fresh bundle, it confirms the GPU pack separately. Keep `current` on error or if the GPU pack is declined or fails.
- Publish the staged bundle with `renamebusy.ReplaceDir`, not `Replace`. On Windows a scanner holding any extracted file open makes the directory rename fail with `ERROR_ACCESS_DENIED`, which `Replace` does not retry.
