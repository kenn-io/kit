# Embedlocal invariants

- Keep this package free of native inference dependencies so discovery callers can use it without loading a model.
- Keep the `search-by-meaning` marker exactly `yes\n`; older readers accept only those bytes.
- `Version` is `"2"` for any-GGUF multi-model servers; discovery never reuses older `"1"` servers.
- `Install` prefetches the built-in default text model (`embedassets.DefaultTextHFRef`) when `InstallOptions.Model` is empty, a `nomic-embed-text*` alias, or that reference, by running the installed `kennembed -resolve-model <ref>` subprocess under the caller's context, skipping every other model, `LLAMA_ARG_OFFLINE` offline installs, and `SourceDir` installs. It checks `-resolve-model <ref> -offline` first so already-cached installs stay offline, and confirms with `Confirm` before any network download. Other Hugging Face references are not prefetched: llama.cpp's download plan has no file sizes, so `Confirm` could not be told their size; they download on first use.
- The `nomic-embed-text*` aliases always mean the built-in nomic model. Do not add a server, CLI, or environment setting that changes what they resolve to: a client that reuses a running server would get another model's vectors under the same name.
