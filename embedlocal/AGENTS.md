# Embedlocal invariants

- Keep this package free of native inference dependencies so discovery callers can use it without loading a model.
- Keep the `search-by-meaning` marker exactly `yes\n`; older readers accept only those bytes.
- `Version` is `"2"` for any-GGUF multi-model servers; discovery never reuses older `"1"` servers.
- `Install` prefetches the default text model (`InstallOptions.DefaultModel` when set to an HF ref, otherwise `embedassets.DefaultTextHFRef`) by running the installed `kennembed -resolve-model <ref>` subprocess under the caller's context, skipping local paths, `ollama:` names, face installs, `LLAMA_ARG_OFFLINE` offline installs, and `SourceDir` installs. It checks `-resolve-model <ref> -offline` first so already-cached installs stay offline, and confirms with `Confirm` before any network download.
