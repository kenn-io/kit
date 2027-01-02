---
type: Guide
title: "Installing the local embedding server"
description: "Install and operate the local embedding server, any-GGUF text models, Ollama and offline setups, and face assets."
generated: { by: antigravity/gemini-4-neon-high, at: "2027-01-02T13:47:26Z" }
---

# Installing the local embedding server

Apps share a verified server and installed models under `~/.kenn/embeddings` while retaining their own provider and enabled settings. See [embedlocal](https://pkg.go.dev/go.kenn.io/kit/embedlocal) for when to record and read the shared choice and how to handle errors. Completed installations work offline. Downloading missing files asks for their remaining download size. An optional `Progress` callback reports bytes downloaded for the bundle, face model files, and GPU packs. It excludes text and image reader prefetches, whose approximate size is included in `Confirm`. The installer serializes callers and reserves `.install-*` directories for temporary downloads.

`InstallOptions.Model` selects `embedlocal.TextModel`, `embedlocal.FaceModel`, `embedlocal.VisionModel`, `embedlocal.OCRModel`, `embedlocal.TinyOCRModel`, or any valid text model reference. Kenn apps pass `embedlocal.Granite30MModel` explicitly. An empty selector falls back to `TextModel`, the Nomic model. Faces download only AuraFace-v1 and YuNet, 260,926,740 bytes, plus the platform archive size when needed. Text models are not pinned in a catalog: after installing the server bundle and any eligible GPU pack, `Install` prefetches the built-in default text model (`nomic-ai/nomic-embed-text-v1.5-GGUF:F16`) into llama.cpp's Hugging Face cache via `kennembed --resolve-model` when `Model` names it or is empty. It also prefetches the offered Granite 30M, EmbeddingGemma 300M, Nemotron 3.5 Embed 1B, and Nemotron 3.5 Embed 8B models when explicitly selected. See the [model comparison](embedding-models.md) for their quality and costs. Apps that need more than one model can call `Install` once for each. It skips the fetch for `LLAMA_ARG_OFFLINE` offline installs and `SourceDir` installs. Other text models are fetched on first use through llama.cpp's Hugging Face cache or loaded directly from disk. Text installations prefer the current bundle. When only an older complete bundle is cached, an approved install downloads the current one. Face and image reader installations require the current bundle. Call `Install` before requesting inference.

Use the same model selector in `embedlocal.Options` when calling `Endpoint`. When `Model` is empty or a `nomic-embed-text*` alias, `DefaultModel` is empty or Nomic, and `SkipOllama` is false, discovery prefers Ollama if it has the requested tag (`latest` by default). The full Nomic Hugging Face reference does not trigger an Ollama probe. Granite and face discovery select kennembed directly. The server lists its text capability, image readers, and installed face models at `/v1/models`. It resolves individual GGUF references on demand.

This version of Kit requires kennembed protocol 2. Apps built with Kit v0.66.0 require protocol 1, so update apps that share a server together. If a protocol 1 server owns the data directory, discovery alone returns `ErrNotFound`. When given an executable, `Endpoint` reports the incompatible server's PID so you can stop it before starting the new server.

## Reading an image

Call `RecommendedOCRModel` once and keep the name for installation and every read. Kit recommends GLM-OCR on Apple silicon and on Linux or Windows with a visible NVIDIA card. Otherwise it recommends PP-OCRv6 tiny, which runs on the CPU and reads only level text.

```go
model, err := embedlocal.RecommendedOCRModel(ctx)
if err != nil {
    return err
}
status, err := embedlocal.Inspect(ctx, embedlocal.Options{Model: model})
if err != nil {
    return err
}
showEstimate(status.DownloadBytes)
dir, err := embedlocal.DefaultDir()
if err != nil {
    return err
}
inst, err := embedlocal.Install(ctx, embedlocal.InstallOptions{DataDir: dir, Model: model, Confirm: confirm})
if err != nil {
    return err
}
baseURL, err := embedlocal.Endpoint(ctx, embedlocal.Options{DataDir: inst.DataDir, Executable: inst.Executable, Model: model})
if err != nil {
    return err
}
reader := embedclient.ImageReader{BaseURL: baseURL, Model: model}
text, err := embedclient.ReadImageWith(ctx, reader, image)
if err != nil {
    return err
}
return saveText(text, reader.Processor())
```

`DownloadBytes` estimates the missing server and reader files but excludes GPU files. Tiny needs 6,243,229 bytes in `DataDir/pp-ocrv6-tiny`; GLM-OCR needs 1,434,837,056 bytes in `DataDir/glm-ocr`. After a server upgrade, until the new server is installed, both `DownloadBytes` and the `Confirm` count include an image reader's full size even if it is already on disk. Only missing files are downloaded. Ask for approval using the byte count passed to `Confirm`. A first install on an NVIDIA computer can call it a second time for GPU files. If the running server lacks the requested reader, `RestartRequiredError` identifies its PID.

Pass a PNG or JPEG up to 20 MiB and 8,192 pixels per side. Kennembed resizes large screenshots. Tiny reads opaque images: dark text on a transparent PNG can return empty text with no error, so pass an opaque image. Only the context sets a deadline. For an image without text, the result can be empty or describe the image. GLM-OCR shares 8,192 tokens between the prompt, image, and answer. A cut-off answer returns `embedclient.ErrIncompleteOCR` and no partial text. Store `reader.Processor()` with the text to identify the pinned model revision.

Set `reader.APIKey` if the reader requires a key. For plain HTTP beyond loopback, set `TrustPrivateNetwork: true` only if you trust the network carrying the image and key. An empty `Model` and the simpler `embedclient.ReadImage` both use GLM-OCR.

For general image chat, select `embedlocal.VisionModel` in both calls to install and discover Qwen.

Run `kennembed --resolve-model Qwen/Qwen3-VL-2B-Instruct-GGUF:Q8_0` to download the reader and its image projector (about 2.3 GB). The command prints both paths. The first chat request also downloads missing files.

Send `POST /v1/chat/completions` with that model name and one `user` message. Set `content` to an array with one `text` part followed by one `image_url` part. Use a base64 JPEG or PNG data URL in `image_url.url` (20 MiB, 4,194,304 pixels, and 4,096 pixels per edge at most). The server returns one answer without streaming. Set `max_completion_tokens` to change the default of 1,024 output tokens. The prompt, image, and answer share 8,192 tokens. The reader shares resident-model slots with text models; check the server release for its default limit.

## Paired text and image models

Run `kennembed --resolve-model nomic-embed-multimodal-v1.5` to prepare [Nomic Text v1.5](https://huggingface.co/nomic-ai/nomic-embed-text-v1.5-GGUF/tree/0188c9bf409793f810680a5a431e7b899c46104c) and its [vision partner](https://huggingface.co/nomic-ai/nomic-embed-vision-v1.5/tree/e3a725bce72db07ca4adb1d83da08903f3ee02f8). The command reuses the F16 GGUF cache, downloads the 374,487,555-byte vision model under the data directory if needed, verifies both hashes and prints an immutable pair ID. Add `--offline` to require both files locally. Starting the server does not download pairs.

To register another known pair, add a table to `~/.kenn/kennembed.toml` or the file selected by `--config`. The example uses local copies of the same two Nomic files. Put them in a `models` directory beside the config file. If you use different exports, replace the hashes with the lowercase SHA-256 digests of your files.

```toml
[[model_pairs]]
name = "my-photos-v1.5"
recipe = "nomic-768-v1"
text = "./models/text.gguf"
text_sha256 = "f7af6f66802f4df86eda10fe9bbcfc75c39562bed48ef6ace719a251cf1c2fdb"
vision = "./models/vision.onnx"
vision_sha256 = "53b4287e459193019bed6e094014344d4f3c892bd22b7159bf398d71eb82d750"
```

Run `kennembed --offline --resolve-model my-photos-v1.5` to verify both files and print the pair ID. Repeat the table for each pair, then restart Kennembed. Built-in names are reserved. The text selector accepts a Hugging Face reference, an Ollama reference or a local GGUF. Use explicit relative paths such as `./models/text.gguf` for files beside the configuration. Vision uses a local ONNX file. Use trusted, self-contained exports. Each hash covers one file. Split GGUFs work for standalone text only.

Only `nomic-768-v1` is supported. The operator must confirm that the encoders were trained together and use this recipe. Equal widths and Hub metadata alone cannot establish compatibility. Changing a hash or the recipe changes the ID. Moving the files preserves it. The default text model stays independent.

### Search text and JPEG previews together

1. Prepare the pair with `--resolve-model`. To reach the local server from Go, use `embedlocal.Endpoint` with `SkipOllama: true` and the usual text service settings. Pair names belong in the HTTP API.
2. Call `GET /v1/models/nomic-embed-multimodal-v1.5` or substitute a configured name. This describes the recipe even when files are missing. Discovery performs no downloads. A 404 means this server does not offer that pair. The compact `/v1/models` list stays unchanged.
3. Store the returned `model` value with the index. Use that exact value for every document and query on `POST /v1/embed`. Kennembed rejects a bare name with 400 and a stale ID with 409 `vector_space_mismatch`. Rebuild the index to adopt a changed pair. Missing or corrupt files give 424 `model_unavailable` on load.

For example, replace the placeholders with the full ID and base64 JPEG bytes. The returned vectors follow input order. Separate requests work the same way.

```json
{
  "model": "<model from discovery>",
  "inputs": [
    {"role": "document", "media_type": "image/jpeg", "data": "<base64>"},
    {"role": "document", "text": "search_document: A beach in winter"},
    {"role": "query", "text": "search_query: a red umbrella by the sea"}
  ]
}
```

Use the role prefixes from discovery exactly once. For `embedclient.Client.EmbedInputs`, configure the prefixes in `Roles` and supply plain text. Send JPEG previews as documents, up to 20 MiB, 1,048,576 pixels and 4,096 pixels per edge. The server resizes RGB to 224 × 224 and normalizes the first vision token. Text uses mean pooling. Both return 768 L2-normalized values for cosine search. The OpenAI text and face endpoints keep their existing inputs.

## Any-GGUF text models

Text embeddings run on `llama.cpp` (`b13171`) on every engine (CUDA, Metal, Vulkan, and CPU). Any GGUF embedding model that `llama.cpp` supports works as-is with no catalog entry or code change:

- **Tokenization:** Uses the GGUF's own vocabulary and special-token configuration (`llama_model_get_vocab` and `llama_tokenize`), preserving trailing SEP/EOS tokens when truncating at the GGUF training context length (`n_ctx_train`). Each worker starts with space for up to 2,048 tokens and grows as needed. It retains that memory until the model closes. A failed context allocation returns an error and leaves the previous context available for shorter requests. Long inputs can require substantially more memory. Check the publisher's recommended input length, which can be shorter than the GGUF limit.
- **Pooling:** Leaves pooling to the GGUF metadata (`LLAMA_POOLING_TYPE_UNSPECIFIED`), supporting MEAN, CLS, and LAST pooling. Models whose effective pooling type is NONE or RANK, or encoder-decoder models, are rejected with HTTP 400 (`not an embedding model`).
- **Encode/decode and memory:** Selects `llama_encode` or `llama_decode` from the model architecture (`llama_model_has_encoder` / `llama_model_has_decoder`) and clears context memory (`llama_memory_clear`) before each batch, matching `llama.cpp`'s `examples/embedding/embedding.cpp`.
- **Dimensions:** Omit `dimensions` or send zero for the model’s full output width, including any learned projection (`llama_model_n_embd_out`). To save index space, request a shorter vector on both documents and queries. Both HTTP routes L2-normalize the result. Requests above the output width fail with HTTP 400.
  - Kennembed recognizes shortening recipes by the GGUF’s `general.name`. [Qwen3 Embedding](https://huggingface.co/Qwen/Qwen3-Embedding-0.6B) accepts 32 through the model’s output width. For example, use `"dimensions": 768` with the 1,024-dimensional 0.6B model.
  - For [Nomic Embed Text v1.5](https://huggingface.co/nomic-ai/nomic-embed-text-v1.5#adjusting-dimensionality), shortening centers all 768 values before taking the prefix. This gives the same direction as LayerNorm followed by truncation and L2 normalization. Rebuild shortened Nomic indexes created with plain prefix truncation before querying them with this version. Full-width Nomic vectors are unchanged.
  - Other GGUFs, including files with unrecognized metadata, use prefix truncation. Check the model card for Matryoshka training before relying on shorter vectors for retrieval.
- **Multiple models:** Requests for the same model share a single load and batching queue. By default the pinned server keeps one model in memory. Raise [`max_resident_models`](#limit-work-on-a-shared-machine) if you switch between models often.

### Model references

Clients name a text model in the `model` field of `/v1/embeddings` or `/v1/embed`, in one of four ways:

1. **Default aliases:** `nomic-embed-text`, `nomic-embed-text:latest`, and `nomic-embed-text:v1.5` always resolve to `nomic-ai/nomic-embed-text-v1.5-GGUF:F16`. No setting changes what they mean, so two clients that send the same name get vectors from the same model. To use another model, name it in the request, or set a default model (below).
2. **Hugging Face reference (`<user>/<repo>[:quant]`):** Resolved and downloaded through `llama.cpp`'s own `libllama-common` downloader (`common/download.h` and `common/hf-cache.h` at `b13171`) via a small C shim library (`libkennembed-hf`) shipped beside `libllama`. Behavior—quant tag resolution, default quant selection, split GGUFs, SHA-256 verification, and cache layout—matches `llama-server -hf` identically. Both programs can reuse a download when they use the same model directory.
3. **Local file path (any extension or extensionless):** Any file path on disk (for example `/models/model.gguf`, a split GGUF first shard `model-00001-of-00002.gguf`, or an extensionless Ollama blob `blobs/sha256-<hex>`). Files are identified by the 4-byte `GGUF` magic header rather than by filename extension; non-GGUF files are rejected with a clear error. On Windows, network share paths (`\\server\share\...`, `//server/share/...`) are refused with HTTP 400 before any file access, so a request cannot make the server send your Windows credentials to another machine; copy the model to a local disk instead. Local paths bypass the Hugging Face shim completely and require no network.
4. **Ollama local store (`ollama:<name>[:tag]`):** Resolves models straight from Ollama's local store, read-only and in place, with no running Ollama server required. Follows Ollama's manifest and name parsing rules (default registry `registry.ollama.ai`, default namespace `library`, implicit `:latest` tag, `hf.co/...` names, `manifests-v2` and legacy `manifests`, `application/vnd.ollama.image.model` layer, and `blobs/sha256-<hex>`). Reads `OLLAMA_MODELS` (trimming outer whitespace and quotes, matching Ollama) and defaults to `~/.ollama/models`. Ollama's Linux service runs as its own user and stores models in `/usr/share/ollama/.ollama/models`; set `OLLAMA_MODELS` to that folder for `kennembed`, and make sure your user can read it. `kennembed` never writes to, locks, or copies into Ollama's store. Non-GGUF model layers (such as safetensors or MLX weights) and models with adapter layers (`application/vnd.ollama.image.adapter`) are rejected with a clear error.

### Use Nemotron 3.5 Embed for text search

Pick one of these community GGUFs and use it for both indexing your documents and running queries. If you switch between 1B and 8B later, rebuild your index regardless of the vector length you request.

| Model reference | Text download | Full dimensions |
|---|---:|---:|
| [`W4D/Nemotron-3.5-Embed-1B-GGUF:Q4_K_M`](https://huggingface.co/W4D/Nemotron-3.5-Embed-1B-GGUF/tree/bc2dc582c91bacdbaa58c31b9302ad2ccb4bc970) | 749 MB | 2,048 |
| [`maternion/Nemotron-3.5-Embed-8B-GGUF:Q4_K_M`](https://huggingface.co/maternion/Nemotron-3.5-Embed-8B-GGUF) | 4.90 GB | 4,096 |

Kennembed downloads the model on your first request, and the server log shows which device loads it. To fetch the model ahead of time for offline use, run `kennembed --resolve-model W4D/Nemotron-3.5-Embed-1B-GGUF:Q4_K_M`, then repeat with `--offline` to confirm the cache is ready.

To try it out, send this request to `POST /v1/embeddings`. Start searches with `query: ` and documents with `passage: `, keeping the trailing space in both. If you configure those prefixes in the Go client's `Roles`, pass plain text to the client.

```json
{
  "model": "W4D/Nemotron-3.5-Embed-1B-GGUF:Q4_K_M",
  "input": [
    "query: How can I reset my forgotten password?",
    "passage: To recover access to your account, click Forgot password and follow the link sent to your email.",
    "passage: Bake the sourdough loaf in a Dutch oven at 450 degrees Fahrenheit for 35 minutes."
  ]
}
```

Compare the first vector with each passage using cosine similarity. The account recovery passage should score higher. On Linux with a Radeon 8060S and Vulkan, Kennembed v0.1.0 returned scores of 0.685 and 0.076 for 1B. Use the ranking as your check. Exact scores can vary by device.

Keep each input within the 32,768-token limit NVIDIA documents for [1B](https://huggingface.co/nvidia/Nemotron-3.5-Embed-1B-BF16#input) and [8B](https://huggingface.co/nvidia/Nemotron-3.5-Embed-8B-BF16#input). Check that limit yourself, since these GGUFs report 262,144.

These GGUF references support text search only, and Kennembed skips Nemotron's separate vision projector (`mmproj`). For text search over JPEG previews, use the [Nomic pair](#paired-text-and-image-models).

### Default model and configuration

A request to `/v1/embeddings` with no `model`, and `embedserver.Local.Encode`, use the server's default text model. The server falls back to Nomic when no default is configured; Kenn apps pass `embedlocal.Granite30MModel` explicitly. The default never changes what the `nomic-embed-text` names mean. The Kit `/v1/embed` route requires `model`, as the [Kit HTTP contract](embedding-http.md) says.

`kennembed` reads its settings from flags, then `KENNEMBED_<KEY>` environment variables, then a TOML config file, `~/.kenn/kennembed.toml` by default (`--config` names another; a missing default file is fine, an unknown key is an error). A relative path in the file is relative to the file.

| Key | Flag | Environment | Meaning |
|---|---|---|---|
| `model` | `--model` | `KENNEMBED_MODEL` | Default text model: any model reference above |
| `model_pairs` | — | — | Additional known text and vision pairs, read from TOML |
| `listen` | `--listen` | `KENNEMBED_LISTEN` | Loopback address, default `127.0.0.1:0` |
| `data_dir` | `--data-dir` | `KENNEMBED_DATA_DIR` | Data directory, default `~/.kenn/embeddings` |
| `library` | `--library` | `KENNEMBED_LIBRARY` | ONNX Runtime library, default beside the executable |

```toml
model = "Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0"
```

To use your own embedding GGUF, set the top-level `model` before any `[[model_pairs]]` tables. This example loads `models/text.gguf` next to the config file.

```toml
model = "./models/text.gguf"
```

Restart Kennembed and omit `model` from `POST /v1/embeddings` to use this default. Include any prefixes the model publisher specifies in the input strings. For example, Nomic Embed Text v1.5 uses `search_query: ` and `search_document: `.

`embedlocal.Options.DefaultModel` passes `--model` when `Endpoint` starts `kennembed`. When it is set, `Endpoint` refuses a running server with another default (`*embedlocal.DefaultModelError`) or an older server without `/v1/models` (`*embedlocal.RestartRequiredError`), because a request with no model would get that server's model, and it uses Ollama only when the default is nomic. `GET /v1/models` reports the server's canonical default as `default`.

To run your own server alongside the shared one, set `EphemeralPort: true` with a separate `DataDir` so a fixed `listen` port won't prevent the second server from starting.

To pre-resolve or verify a model reference from the command line without starting the HTTP server, run `kennembed --resolve-model <ref-or-path>` (add `--offline` to require a local or cached hit).

### Limit work on a shared machine

When several apps use the same Kennembed server, they share its capacity. To leave more GPU time for other work, start with one GPU batch at a time. To keep a bulk indexer from filling memory with queued documents, also set limits on requests, inputs and tokens.

Put these settings at the top of `~/.kenn/kennembed.toml`, before any `[[model_pairs]]` tables, then restart the server. These example values apply to one running instance.

```toml
max_gpu_batches = 1
max_resident_models = 2
max_concurrent_loads = 1
max_pending_requests = 16
max_pending_inputs = 256
max_pending_tokens = 65536
requests_per_second = 20
```

| Setting | What it counts | Default when omitted or zero |
|---|---|---|
| `max_gpu_batches` | Simultaneous GPU inference calls across text models, JPEG retrieval and faces. Each text model can run up to two batches. | 2 |
| `max_resident_models` | Text models or bound text and image pairs in memory, including loads in progress. Each pair counts as one. | 1 |
| `max_concurrent_loads` | Models loading at once, including downloads. A text and image pair loads together. | 1 |
| `max_pending_requests` | Inference requests from before the server reads their bodies through the response | Unlimited |
| `max_pending_inputs` | Text inputs, JPEG previews and individual face boxes across those requests | Unlimited |
| `max_pending_tokens` | Text tokens counted by each model's tokenizer, including special tokens | Unlimited |
| `requests_per_second` | Average inference request rate with room for a one-second burst | Unlimited |

Each setting accepts a nonnegative integer. For example, `KENNEMBED_MAX_GPU_BATCHES=2` overrides the file and `--max-gpu-batches=1` overrides both. Go callers can pass the same limits in `embedserver.Options.Limits`. GPU concurrency controls how many calls can run together. A single call can still use the whole GPU.

When a new model needs room, Kennembed unloads the least recently used idle model. If every slot is busy, the request gets HTTP 429. Downloaded files stay on disk. The limit counts models, so allow enough memory for the largest combination you plan to use. Face detection and recognition use separate, fixed models.

The pending totals include queued and running work on `/v1/embed`, `/v1/embeddings` and `/v1/faces`. Ping and model discovery remain available. If the server is busy, wait at least the number of seconds in the HTTP 429 `Retry-After` header before retrying. If a request exceeds the input or token budget on its own, the server returns HTTP 413. Split the batch or shorten the input before resending it.

For example, with the settings above, 32 chunks of 2,048 tokens each fill the 65,536-token budget. A 33-chunk request gets HTTP 413. If one app is already processing 16 chunks, a second app can send another 16. Sending 17 at once gets HTTP 429 until capacity frees up.

To see how busy the server is, request `GET /api/ping` and read the `pressure` object.

- `pending_requests`, `pending_inputs` and `pending_tokens` show reservations held by unfinished requests.
- `queued_inputs` and `queued_tokens` count text waiting for a GPU batch. `active_gpu_batches` includes image and face inference.
- `active_loads` counts loads in progress. `loaded_models` counts resident text models and pairs.
- `evictions` and `rejected_requests` count model evictions and limit refusals since startup. Kennembed logs the first refusal and each doubling of that count.

Kit’s Go client automatically waits and retries when local Kennembed is busy. Use a context deadline to bound the wait. An explicit `embedclient.Options.Retry` policy takes precedence. Set `Retry: embedclient.Retry{MaxAttempts: 1}` to return the first 429 to your application. On HTTP 413 the client reduces the batch size for text inputs and face boxes. If a single input or box still fails, the caller receives the error.

### Hugging Face environment variables

Apps using `embedlocal` store models in `~/.kenn/embeddings/hf` (or `DataDir/hf`) so clearing the system cache leaves search available offline. If you set `LLAMA_CACHE`, `HF_HUB_CACHE`, `HUGGINGFACE_HUB_CACHE`, or `HF_HOME`, apps keep using your chosen folder instead.

Without an override, installation and server startup reuse referenced snapshots from the default Hugging Face cache under `XDG_CACHE_HOME` or `~/.cache`. They hard-link or copy all GGUF files in snapshots with pooling metadata and in the image chat model's snapshots. The original files stay in place. If a copy fails, search may be unavailable for that model until you fix the cause and retry installation or restart the server. If the default cache is on another drive, copying any large model can exceed the server start deadline (2 minutes by default) and keep search from starting. Run `Install` without a deadline to finish the copy.

`Install` downloads into the default cache first so an older server can use the model, then verifies it in `DataDir/hf`. If an older app downloads a model while an updated server is running, restart the server or run `Install` from an updated app to reuse that download offline. A server you start by hand keeps the default cache. To use the app's models, set `LLAMA_CACHE` to the same `hf` directory or assign `installation.Environ()` to `exec.Cmd.Env` in Go.

For Hugging Face references resolved through `libllama-common` (`b13171`), `kennembed` passes `llama.cpp`'s own environment variables through unchanged:

- **Cache directory** (`common/hf-cache.cpp` `hf_cache::get_cache_directory()`): checked in order `LLAMA_CACHE`, `HF_HUB_CACHE`, `HUGGINGFACE_HUB_CACHE`, `HF_HOME` (`$HF_HOME/hub`), `XDG_CACHE_HOME` (`$XDG_CACHE_HOME/huggingface/hub`), falling back to `~/.cache/huggingface/hub` (`%USERPROFILE%\.cache\huggingface\hub` on Windows).
- **Endpoint / mirror override** (`common/download.cpp` `get_model_endpoint()`): `MODEL_ENDPOINT`, falling back to `HF_ENDPOINT` (defaults to `https://huggingface.co/`).
- **Authentication** (`common/arg.cpp` / `hfshim.cpp`): `HF_TOKEN`.
- **Offline mode** (`common/download.cpp` / `hfshim.cpp`): `LLAMA_ARG_OFFLINE=1` (or `true`/`yes`/`on`). Kennembed checks only the selected model directory before trying the network.

## Offline installation (behind a firewall)

`kennembed` supports air-gapped and firewalled environments with zero internet access:

1. **Pre-stage pinned binaries, face models, and GPU packs into a local directory.** Download the required upstream files onto a machine with internet access and place them under their upstream filenames in a single directory (for example `/srv/kennembed-mirror/`).
2. **Install from `SourceDir`.** Call `embedlocal.Install` with `InstallOptions.SourceDir` pointing at that directory. `Install` reads every required bundle archive, face model file, and eligible GPU pack archive from `SourceDir` with no network requests, verifying every file against its pinned byte size and SHA-256 digest. Wrong digests are rejected immediately. If any required file for this host is absent from `SourceDir`, `Install` fails with `*embedassets.MissingSourceAssetsError` listing the exact filenames and upstream URLs to fetch.
3. **Supply local text GGUF weights.** Set the default model or name a local GGUF file path in the request's `model` field (single, split, or extensionless blob), an `ollama:<name>[:tag]` model already pulled into `OLLAMA_MODELS`, or a Hugging Face reference already populated in `LLAMA_CACHE` / `HF_HUB_CACHE` with `LLAMA_ARG_OFFLINE=1`.

## GPU inference

Check `Installation.GPUPack` after `embedlocal.Install`. Its `Status` distinguishes a cached or newly installed pack, a missing approval callback, a declined download and a failure. On failure, `Err` explains what happened even when the base installation is usable. An empty status means no separate pack was selected.

The server probes hardware once at startup and verifies each optional pack when it first needs the engine. A second application can install a pack before a model’s first load. Already loaded models keep their engine until the server restarts. The server log reports the engine each model actually uses.

- **NVIDIA GPUs (all cards, RTX included, compute capability 7.5+ on Linux x64, Linux arm64, Windows x64, and WSL2):**
  - **Text (`llama-cuda`):** `embedlocal.Install` offers an on-demand `llama.cpp` CUDA backend pack (`packs/llama-cuda/`) downloaded from the pinned official `ggml-org/llama.cpp` `b13171` GitHub release (only `libggml-cuda.so`/`ggml-cuda.dll` and the three CUDA runtime/cuBLAS libraries are extracted and loaded into the base `llama.cpp`). If the pack is absent or fails, text falls back to `llama.cpp` Vulkan where a Vulkan driver exists (not on WSL2) and then `llama.cpp` CPU.
    - CUDA minor-version compatibility covers precompiled cubins (SASS) down to the toolkit's major driver floor, while PTX JIT requires a driver matching the toolkit that generated the PTX. Linux x64 pins CUDA 12.8 (cubins for 8.6, 8.9, 12.0 need driver 525+; PTX for T4, RTX 20, A100, H100, B200, B300 needs driver 570+). Linux arm64 and Windows x64 pin CUDA 13.5 (cubins for 8.6, 8.9, 10.3, 12.0, 12.1 need driver 580+; PTX for T4, RTX 20, A100, H100, GH200, B200 needs driver 620+).
    - Linux `libggml-cuda.so` needs `GLIBCXX_3.4.30` (GCC 12) and `GLIBC_2.38` (Ubuntu 24.04 or equivalent); older distros fail `dlopen` cleanly and fall back to Vulkan or CPU.
  - **Faces and image retrieval (`tensorrt-rtx` on bare-metal RTX CC 8.6, 8.9, or 12.0+ with driver 580+):** `embedlocal.Install` offers the on-demand TensorRT RTX execution provider plugin (`packs/nvidia-trtrtx/`) downloaded from official NVIDIA PyPI wheels. Other NVIDIA cards and WSL2 run image models on ONNX Runtime CPU.
- **AMD and Intel on Linux and Windows:** text runs through the `llama.cpp` Vulkan build bundled beside `kennembed` (with GCC's OpenMP runtime on Linux). Users install nothing beyond their graphics driver and Vulkan support. The server prefers a discrete GPU and uses an integrated one when there is none; software drivers such as lavapipe do not count. Faces and image retrieval run on ONNX Runtime CPU.
- **Apple silicon Macs:** text runs through `llama.cpp`'s bundled Metal build and image models use CoreML with CPU fallback for unsupported operations. On an M5 Max it embedded 2,048-token chunks at 15 to 22 per second, against under 1 per second on the CPU, and short inputs at about 310 per second, using a quarter of a CPU core.
- **CPU fallback everywhere:** When no accelerated backend is installed or can open the model, text falls back to `llama.cpp`'s bundled CPU backend (`ggml-cpu`). The text engine name remains `"cpu"` (placement `"CPU (llama.cpp)..."`) and `Local.IsCPU()` reports `true` so callers can lower process priority when text runs on CPU. Base `llama.cpp` Vulkan on Linux x64 needs glibc 2.34 and libstdc++ from GCC 12, as in Ubuntu 22.04, Debian 12, and Fedora 36 or later. The server logs once which device runs each loaded model and, on the CPU, why no GPU could.

On a GPU each loaded text model batches requests through its own cross-request queue. Each call to `llama.cpp` packs inputs from all waiting requests up to the runtime's token budget (1,024 on Apple silicon Metal and 1,536 on Linux/Windows Vulkan and CUDA, clamped to the model's context length), taking the first input of each new request before continuing with requests already underway. By default, two GPU calls can run at once across the server, so the CPU can prepare one batch while the GPU runs another. Each model picks the next inputs when a [GPU slot](#limit-work-on-a-shared-machine) becomes available. A new query can then run before an indexing request finishes.

For the same input and GGUF, aim for at least 0.999 cosine similarity across CPU and GPU backends. Results vary with the model, input length and GPU kernels. For example, a 5,001-token input with Qwen3 Embedding 0.6B Q8_0 measured 0.998924 between CPU and AMD Vulkan on Linux. The default Nomic Embed Text v1.5 F16 tests require at least 0.9999 for both CPU versus GPU and batched versus single-input GPU runs.

## Face vectors

`Client.EmbedFaces(ctx, preview, boxes)` sends a JPEG or PNG preview and normalized `{x,y,width,height}` boxes to `POST /v1/faces`. The server ignores EXIF orientation tags and reads raw pixels directly, so the caller must rotate the preview pixels to match any EXIF orientation and remove the orientation tag before sending it. Coordinates start at the top left of that oriented preview, before any authored rotation. Box edges allow rounding error up to `1e-6`. The preview may contain at most 40 million pixels and 128 boxes; the encoded request retains the 64 MiB limit. `GET /v1/models` lists the default text alias and any face models with complete files at the pinned sizes. Loading face models verifies their SHA-256 digests.

The response preserves every input index. Each embedding is a 512-number unit vector, or JSON null when YuNet finds no face in the box. Decode and inference failures fail the request. The response also carries `model`, `revision`, and `recipe`; persist all three with vectors to distinguish their identity across future model or alignment changes.

AuraFace-v1 is pinned at `af6d057c9b0ec4071d4c49c80e3539258798b609`, and YuNet at `f12e12798e8314f7c074a6656816c048dcc95b7a`. Each box is resized proportionally to a longest side of 320, padded to 640 square, and searched with YuNet at confidence 0.6. The detector matching the requested box with greatest overlap supplies five landmarks for an ArcFace similarity fit. The aligned 112-square image uses BGR planes with `(value-127.5)/128` preprocessing. Bundles carry AuraFace's Apache-2.0 and YuNet's MIT notices.

On macOS both face models run through CoreML, which compiles them in about 1.5 seconds when they first load. YuNet may use every compute unit, including the Neural Engine. AuraFace uses the CPU and GPU only, because the Neural Engine rejects its unbounded batch dimension. On an M5 Max this cut AuraFace from 53 to 8 ms per face. If CoreML cannot load a model, the server prints one line and runs that model on the CPU. CoreML and CPU vectors differ by about 1e-4 in Euclidean distance, so stored face vectors stay valid.

Native acceptance uses the public astronaut sources and explicit person boxes under [Kennembed’s face fixtures](https://github.com/kenn-io/kennembed/tree/main/embedserver/testdata/faces). Fixture staging verifies source sizes and hashes before the server starts. Native tests report maximum same-person and minimum different-person Euclidean distances, and the distance that separates them. On Linux amd64, the original manifest produced a maximum same-person distance of 1.182335 and a minimum different-person distance of 1.237758, so 1.23 separates it. Adding the Scott annotation lowers the minimum different-person distance to 1.196469; use 1.189402 for this expanded corpus. Both Gemini-8 faces return vectors. The obscured EVA-training face returns null.

Missing or corrupt model assets return HTTP 424 with the installation error; clients can install the requested model and retry.

Call `embedlocal.Inspect(ctx, embedlocal.Options{DataDir: dir, Model: model})` before offering a download. Use `Installed` to show whether inspection found a usable server and the required files for the selected model. Inspection checks file types and sizes. It checks text models even when `LLAMA_ARG_OFFLINE` is set or the model isn’t in the built-in table. A timed-out model check reports `Installed: false` even if the model is cached.

`DownloadBytes` estimates the size of missing files and includes a server upgrade even when the older server works. It excludes GPU files and models that `Install` doesn't prefetch. `Install` verifies contents and may request a download even when `Installed` is true. To reuse the installation without downloading, omit `Confirm` or decline. To download an upgrade or GPU files, approve the byte count passed to `Confirm`, which can exceed the estimate.

Inspection checks the install lock with a shared reader that coexists with other inspections. `Installing` means an installer holds the exclusive lock and has a staging directory for approved work. Waiting for confirmation and leftover staging from an interrupted install report idle. Inspection leaves missing directories absent and existing files untouched. The snapshot is advisory because another installer may publish files afterward. When a compatible `kennembed` server is already running in `DataDir`, `Inspect` also reads its `/api/ping` build provenance (`RunningBuild`, `RunningPID`) and compares it with the installed server's `--version-json` record (`InstalledBuild`). After an app update installs a newer server build, `RestartRequired` is `true` until you stop `RunningPID` so the newer build can start; `Endpoint` continues reusing the compatible running server so apps on different versions can share it. For models other than faces, `Inspect` runs the installed server offline to look for the model for at most 10 seconds and counts the model as missing on timeout. When `Model` is empty or a `nomic-embed-text*` alias, `DefaultModel` is empty or Nomic, and `SkipOllama` is false, `OllamaAvailable` reports the result of probing local Ollama for the requested tag, with a 500 millisecond deadline and redirects refused. The full Nomic Hugging Face reference does not trigger the probe. Caller cancellation returns an error. Apps keep ownership of their enabled setting, configured endpoint, provider labels, and indexing progress.

## Developing and releasing kennembed

[Kennembed](https://github.com/kenn-io/kennembed) owns the server, [OpenAPI contract](https://github.com/kenn-io/kennembed/blob/main/openapi.json) and native releases. Direct server users import `github.com/kenn-io/kennembed/embedserver`. The client and installer keep their Kit import paths. Previously tagged nested modules remain available.

To adopt a new release, review its generated `bundles.go` against the archives and checksums and replace `embedlocal/embedassets/bundles.go` with it. Check a fresh install before releasing Kit. The installer verifies the archive size and SHA-256.

The current pin, [v0.6.0](https://github.com/kenn-io/kennembed/releases/tag/v0.6.0), serves protocol 2 and supports `--resolve-model` and `--version-json`. It rejects non-loopback `Host` and `Origin` headers and requires `Content-Type: application/json` on embedding and face requests.

Run `kennembed --version-json` to inspect a bundle without starting the server or loading its configuration. The bundle workflow checks this record after extracting the native archive. It reports the version without the `v`, the full commit, the source revision’s timestamp (not the build time), and the distribution: `github-release` for tags or `github-artifact` for pull request builds. Developer builds omit the distribution and bundle version.

The workflow builds the selected tag's exact source, checks its embedded source revision, and exercises its native executable. It packages Linux (`amd64`, `arm64`), macOS (`arm64`), and Windows (`amd64`, `arm64`) with ONNX Runtime (for faces), the pinned `llama.cpp` `b13171` libraries (`libllama`, `libllama-common`, `libggml`, `libggml-cpu`, and Metal or Vulkan backends), the compiled `libkennembed-hf` C shim library, and distribution notices. Optional NVIDIA GPU packs (`nvidia-trtrtx` for faces and `llama-cuda` for text) download on demand and are not staged into release archives. Pull requests build and exercise their checked-out candidate as workflow artifacts. No bundle workflow is required for unrelated kit releases.
