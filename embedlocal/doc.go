// Package embedlocal finds or starts a local embeddings server.
// Call Endpoint when the app has no configured endpoint or the user chooses
// kennembed. When Model is empty or a nomic-embed-text* alias, DefaultModel is
// empty or Nomic, and SkipOllama is false, Endpoint prefers Ollama on its usual
// loopback port if the requested tag is installed. A full Nomic Hugging Face
// reference does not trigger the probe. Kenn apps select Granite30MModel explicitly.
// Set Options.SkipOllama to skip Ollama and select kennembed.
// Endpoint and Inspect probe Ollama for at most 500 milliseconds and refuse redirects.
// The returned /v1 base URL leaves model names and input recipes to the caller.
// Select FaceModel to discover kennembed directly. A missing requested model
// returns ErrNotFound so the caller can install it with app-owned consent.
// Without a caller deadline, startup waits at most two minutes. A detached
// startup continues loading after cancellation, and later callers can join it.
// Startup diagnostics live in kennembed.log in the shared data directory;
// kennembed.log.1 holds the log of the server before it.
// For a built-in server endpoint, use BatchItems and RequestTimeout when the
// user has not set their own values. When kennembed runs text on the CPU, it
// sends Kit-Batch-Items: 1 and Kit's client lowers its batch size to one input
// after the first successful reply; on a GPU it keeps BatchItems and batches
// across requests.
//
// For screenshots, use RecommendedOCRModel to choose OCRModel (GLM-OCR)
// or TinyOCRModel (PP-OCRv6 tiny). Pass the same name to Inspect, Install,
// Endpoint, and the image reader.
//
// Install and newly started servers use DataDir/hf for Hugging Face models.
// They retain referenced GGUF snapshots with pooling metadata and the image
// chat model from the default cache, leaving the originals in place. Setting
// LLAMA_CACHE, HF_HUB_CACHE, HUGGINGFACE_HUB_CACHE, or HF_HOME overrides
// this behavior. A manually started server keeps llama.cpp's default cache.
// Use Installation.Environ when running the installed executable directly.
//
// TextModels lists the offered models and their indexing estimates. TextInfoFor
// also describes Nomic, the empty-name default. CPUDefaultModel and
// GPUDefaultModel recommend Granite 30M and EmbeddingGemma 300M; callers opt
// into them explicitly. Install prefetches models in that table.
//
// On a first turn-on with no index or chosen model, call RecommendedTextModel,
// show its Title and DownloadBytes in the existing prompt, and pass its Name to
// Install, Endpoint, and each request. Kit's lab timings put EmbeddingGemma on
// the GPU ahead of Granite on one CPU core. DownloadBytes covers the model only;
// with a ready bundle, Install confirms the model and GPU pack together; with
// a fresh bundle, it confirms the GPU pack separately. Keep current on error
// or if the GPU pack is declined or fails. nvidia-smi reads physical GPUs, so
// every GPU must qualify. The probe skips nvidia-smi when CUDA_VISIBLE_DEVICES
// is set to "" or "-1"; other visibility remapping is not parsed.
//
// Call Inspect to check the shared installation and Ollama before presenting
// download choices. Read Installed to see whether Inspect found a usable server
// and the required model files. A timed-out model check reports false even if
// the model is cached. Install verifies files and may still request a download.
// DownloadBytes includes optional server upgrades but excludes GPU files.
// To reuse an installation without downloading, omit Confirm or decline.
// To accept upgrades or GPU files, approve the size passed to Confirm.
// Installing means approved work holds the install lock and a staging directory.
// The advisory snapshot leaves settings, endpoints, and indexing progress to apps.
//
// Call RecordChoice only after a successful explicit turn-on with the built-in server.
// At startup, call ChoiceRecorded to read the shared choice. Only the exact bytes
// `yes\n` under `~/.kenn/embeddings` count, regardless of `Options.DataDir`.
// On a read error, leave the shared choice off. Apps retain their own provider
// and enabled settings.
// RecordServer stores a separate server choice only after explicit consent for
// the named apps to send text there, and ServerFor returns it only to those
// apps. An app uses its own provider first, then its named server, then the
// built-in choice. On a server choice read error, leave that server off.
// ReadServer returns the complete choice for updates, so existing apps can be
// preserved even when the caller is not on the list.
// RecordServer leaves kit-embed-server-choice.lock beside the record; keep it.
//
// kennembed caps GOMAXPROCS (and ONNX Runtime CPU threads, including faces on
// the CPU while text runs on a GPU) to one core unless the cpu-cores file under
// `~/.kenn/embeddings` holds a larger whole number, regardless of
// `Options.DataDir`. RecordCores writes that file; kennembed reads it at
// startup, so a running server needs a restart.
package embedlocal
