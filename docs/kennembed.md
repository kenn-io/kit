---
type: Guide
title: "Installing the local embedding server"
description: "Install and operate the local embedding server and its model assets."
generated: { by: claude-code/claude-opus-5-5, at: "2026-12-11T02:30:04Z" }
---

# Installing the local embedding server

Apps share a verified server and installed models under `~/.kenn/embeddings` while retaining their own provider and enabled settings. See [embedlocal](https://pkg.go.dev/go.kenn.io/kit/embedlocal) for when to record and read the shared choice and how to handle errors. Completed installations work offline. Downloading missing files asks for their remaining download size. An optional `Progress` callback reports bytes downloaded against the exact total as data arrives, so apps can draw a progress bar. The installer serializes callers and reserves `.install-*` directories for temporary downloads.

`InstallOptions.Model` selects `embedlocal.TextModel`, the default, or `embedlocal.FaceModel`. Faces download only AuraFace-v1 and YuNet, 260,926,740 bytes, plus the 20 MB server bundle allowance when needed. Text installations prefer the current bundle. When only an older complete bundle is cached, an approved install downloads the current one. If the model files are complete, the install keeps the older bundle when approval is absent or the download fails. Failed approval or bundle download returns an error if the context is canceled. Face installations require the current bundle. Call `Install` before requesting inference. Direct `kennembed` launches also require installation first; they no longer download the text model at startup. The server loads verified, installed models on demand and makes no network requests. Installing another model makes it available to the running server.

Use the same model selector in `embedlocal.Options` when calling `Endpoint`. Face discovery selects kennembed directly. Discovery returns `ErrNotFound` when the running server lacks the requested model, so the caller can offer installation. An older text server still serves text; face discovery returns `RestartRequiredError` with its PID. Restart that process using the newly installed executable.

## GPU inference

On Linux the server runs the text model on a GPU through the llama.cpp Vulkan build bundled beside it, with GCC's OpenMP runtime. Users install nothing beyond their graphics driver and its Vulkan support. The server prefers a discrete GPU and uses an integrated one when there is none. It falls back to ONNX Runtime on the CPU, with unchanged vectors, when ggml finds no hardware Vulkan device, when llama.cpp cannot load, or when the GPU model is not installed. Software drivers such as lavapipe do not count. llama.cpp needs glibc 2.34 and libstdc++ from GCC 12, as in Ubuntu 22.04, Debian 12, and Fedora 36 or later. On WSL, Ubuntu 22.04 reaches NVIDIA GPUs through CUDA but has no Vulkan driver for them, so the server falls back to the CPU there. The server logs once which device runs the model and, on the CPU, why no GPU could.

Linux text installations download the GGUF conversion of the same weights, 274,290,560 bytes, as an optional file. `Install` asks for it with the other missing files, and `Inspect` counts it. Declining it, or a failed download of only that file, keeps a usable installation that runs on the CPU, so installations made before it keep working. GPU vectors stay within 0.9999 cosine of the CPU path on the parity fixture, so existing indexes need no re-embedding. Faces, macOS, and Windows run on the CPU.

## Face vectors

`Client.EmbedFaces(ctx, preview, boxes)` sends a JPEG or PNG preview and normalized `{x,y,width,height}` boxes to `POST /v1/faces`. Coordinates start at the top left of the EXIF-oriented preview, before any authored rotation. Box edges allow rounding error up to `1e-6`. The preview may contain at most 40 million pixels and 128 boxes; the encoded request retains the 64 MiB limit. `GET /v1/models` lists models with complete files at the pinned sizes. Loading verifies their SHA-256 digests.

The response preserves every input index. Each embedding is a 512-number unit vector, or JSON null when YuNet finds no face in the box. Decode and inference failures fail the request. The response also carries `model`, `revision`, and `recipe`; persist all three with vectors to distinguish their identity across future model or alignment changes.

AuraFace-v1 is pinned at `af6d057c9b0ec4071d4c49c80e3539258798b609`, and YuNet at `f12e12798e8314f7c074a6656816c048dcc95b7a`. Each box is resized proportionally to a longest side of 320, padded to 640 square, and searched with YuNet at confidence 0.6. The detector matching the requested box with greatest overlap supplies five landmarks for an ArcFace similarity fit. The aligned 112-square image uses BGR planes with `(value-127.5)/128` preprocessing. Bundles carry AuraFace's Apache-2.0 and YuNet's MIT notices.

On macOS both face models run on the GPU and Neural Engine through CoreML, which compiles them in about 1.5 seconds when they first load. On an M5 Max this cut AuraFace from 53 to 8 ms per face. If CoreML cannot load a model, the server prints one line and runs that model on the CPU. CoreML and CPU vectors differ by about 1e-4 in Euclidean distance, so stored face vectors stay valid.

Native acceptance uses the public astronaut sources and explicit person boxes under `embedserver/testdata/faces`. Fixture staging verifies source sizes and hashes before the server starts. Native tests report maximum same-person and minimum different-person Euclidean distances, and the distance that separates them. On Linux amd64, the original manifest produced a maximum same-person distance of 1.182335 and a minimum different-person distance of 1.237758, so 1.23 separates it. Adding the Scott annotation lowers the minimum different-person distance to 1.196469; use 1.189402 for this expanded corpus. Both Gemini-8 faces return vectors. The obscured EVA-training face returns null.

Missing or corrupt model assets return HTTP 424 with the installation error; clients can install the requested model and retry.

Call `embedlocal.Inspect(ctx, embedlocal.Options{DataDir: dir})` before offering a download. It reports `OllamaAvailable`, `Installing`, and approximate `DownloadBytes` independently. The byte count adds each incomplete model file's pinned size and a 20 MB allowance when the selected bundle needs an upgrade or repair, including when an older text bundle can still run. Zero means a suitable bundle and the model files are present by type and size; `Install` still verifies model contents, including same-size corruption.

Inspection checks the install lock with a shared reader that coexists with other inspections. `Installing` means an installer holds the exclusive lock and has a staging directory for approved work. Waiting for confirmation and leftover staging from an interrupted install report idle. Inspection leaves missing directories absent and existing files untouched. The snapshot is advisory because another installer may publish files afterward. The only network request probes local Ollama for `nomic-embed-text`, with a 500 millisecond deadline and redirects refused. Set `SkipOllama` to inspect files alone. Caller cancellation returns an error. Apps keep ownership of their enabled setting, configured endpoint, provider labels, and indexing progress.

## Publishing bundles

`internal/embedassets.BundleTag` pins the server independently of ordinary kit updates, alongside the six platform archive names, sizes, and SHA-256 digests in `internal/embedassets/bundle.go`. `embedlocal.Install` downloads the pinned release archive directly from the release download URL without calling `api.github.com`. The current pin is [v0.48.2-face.7](https://github.com/kenn-io/kit/releases/tag/v0.48.2-face.7), which sizes inference threads for CPU limits and includes face inference and all six platform archives with `SHA256SUMS`. For future updates, dispatch `kennembed.yml` with the reviewed release tag, then update `BundleTag` and all six archive sizes and SHA-256 digests in `internal/embedassets/bundle.go` from the release assets and `SHA256SUMS` after all archives and checksums are attached. The following ordinary kit release carries that pin for consumers.

The workflow builds the selected tag's exact source, checks its embedded source revision, and exercises its native executable. It packages Linux, macOS, and Windows for amd64 and arm64 with runtime libraries and distribution notices. Linux archives add the pinned llama.cpp Vulkan libraries and its license. Pull requests build and exercise their checked-out candidate as workflow artifacts. No bundle workflow is required for unrelated kit releases.
