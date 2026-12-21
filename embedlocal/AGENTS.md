# Embedlocal invariants

- Keep this package free of native inference dependencies so discovery callers can use it without loading a model.
- Keep the `search-by-meaning` marker exactly `yes\n`; older readers accept only those bytes.
- `Version` is `"2"` for any-GGUF multi-model servers; discovery never reuses older `"1"` servers.
- Report optional GPU pack outcomes through `Installation.GPUPack` even when the base installation succeeds. Offline source errors and cancellation still fail the installation.
- Pass `Granite30MModel` explicitly in Kenn apps.
- `Install` prefetches the built-in default text model (`embedassets.DefaultTextHFRef`) when `InstallOptions.Model` is empty, a `nomic-embed-text*` alias, or that reference, by running the installed `kennembed --resolve-model <ref>` subprocess under the caller's context, also prefetching the explicitly selected vision model and models in the `textinfo.go` table with their known download sizes, and skipping other models, `LLAMA_ARG_OFFLINE` offline installs, and `SourceDir` installs. It checks `--resolve-model <ref> --offline` first so already-cached installs stay offline, and confirms with `Confirm` before any network download. Other Hugging Face references are not prefetched: llama.cpp's download plan has no file sizes, so `Confirm` could not be told their size; they download on first use. `Inspect` counts a model exactly when `Install` would confirm it, except that a model check that times out counts the model as missing.
- The `nomic-embed-text*` aliases always mean the built-in nomic model. `Options.DefaultModel` (kennembed `--model`) sets what a request with no model gets and must never change what a named model resolves to. When it is set, `Endpoint` refuses a running server whose `/v1/models` `default` differs, and skips Ollama unless the default is nomic.
- kennembed's long flags use `--` (Cobra). Launch it with `--data-dir`, `--listen`, `--model`, `--resolve-model` and `--offline`.
- Keep `textinfo.go` as the list of prefetched and offered models; Nomic is lookup-only. `CPUDefaultModel` is Granite 30M and `GPUDefaultModel` is EmbeddingGemma 300M; these recommendations do not change the Nomic aliases or empty-model default.

- On a first turn-on with no index or chosen model, call `RecommendedTextModel`, show its `Title` and `DownloadBytes`, and pass its `Name` to `Install`, `Endpoint`, and each request; kit’s lab timings put EmbeddingGemma ahead of Granite on one CPU core where recommended.
