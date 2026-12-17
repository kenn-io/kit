---
type: Reference
title: Local embedding model comparison
description: Search quality and resource costs for local text embedding models.
generated: { by: codex/gpt-6.1-terra, at: "2026-12-17T00:24:41Z" }
---

# Local embedding model comparison

Measured on Dec 16, 2026 with `kennembed` v0.2.1 (`llama.cpp` b13171) across four hardware configurations and four search domains: coding sessions, mail, documents, and text extracted from document images.

## Picks and defaults

- **CPU default:** `bartowski/granite-embedding-30m-english-GGUF:F16` (Granite 30M). Indexes 50,000 chunks in 2.4 hours on one CPU core using 127 MiB RAM and 63 MB download, with 0.892 Recall@10 (0.942 nDCG@10 on coding sessions). Every higher-scoring model takes at least 4.5x longer on one CPU core.
- **GPU default:** `ggml-org/embeddinggemma-300M-GGUF:Q8_0` (EmbeddingGemma 300M). Lifts hybrid nDCG@10 from 0.733 to 0.784 and Recall@10 from 0.883 to 0.908, vector nDCG@10 from 0.781 to 0.947, and multilingual nDCG@10 from 0.534 to 0.971 over Granite 30M, while indexing 50,000 chunks in 14.5 minutes on Apple M4 (624 MiB unified memory), 8.5 minutes on NVIDIA RTX A4000, and 3.6 hours on NVIDIA T600 under shared GPU load (530 MiB peak VRAM). `GPUDefaultMemoryBytes` sets a 1 GiB free VRAM floor for this model. Callers choosing the GPU default also need GPU indexing to be faster than `CPUDefaultModel`: the T600 took 3.6 hours versus Granite’s 2.4 hours on one CPU core. The 16+ GB Apple silicon sizing estimate uses the measured 624 MiB M4 unified RAM peak; the free VRAM floor includes headroom over the 530 MiB T600 peak.
- **Offered models:**
  1. **Granite 30M** (`bartowski/granite-embedding-30m-english-GGUF:F16`): 63 MB, English, 384 dims, 512 tokens. CPU default.
  2. **EmbeddingGemma 300M** (`ggml-org/embeddinggemma-300M-GGUF:Q8_0`): 334 MB, 100+ languages, 768 dims, 2,048 tokens. GPU default; replaces Nomic Embed Text v1.5, which scored lower on this corpus.
  3. **Nemotron 3.5 Embed 1B** (`W4D/Nemotron-3.5-Embed-1B-GGUF:Q4_K_M`): 749 MB, 26+ languages, 2,048 dims, 32,768 tokens. Fits 4 GB GPUs (1,496 MiB peak VRAM), scores 1.000 overall vector Recall@10, 0.970 nDCG@10, 0.844 on long-context documents, and 0.982 on document images, leading or tying Qwen3 0.6B, Qwen3 4B, and Snowflake Arctic Embed L v2.0 in those measures. Snowflake scores higher on coding sessions (0.988 vs 0.975) and multilingual queries (1.000 vs 0.963).
  4. **Nemotron 3.5 Embed 8B** (`maternion/Nemotron-3.5-Embed-8B-GGUF:Q4_K_M`): 4.90 GB, 26+ languages, 4,096 dims, 32,768 tokens. Highest quality (1.000 Recall@10, 0.991 nDCG@10, 1.000 long-context); an estimated 8+ GB GPU memory is needed based on the 5,284 MiB peak M4 unified RAM and an out-of-memory result on the 4 GB T600; it took 1.1 hours on RTX A4000.

Nomic Embed Text v1.5 (`nomic-ai/nomic-embed-text-v1.5-GGUF:F16`) stays supported for legacy aliases and the paired vision model, but drops from the offered picker list because EmbeddingGemma 300M scored higher on this corpus. Qwen3 Embedding 0.6B also failed with a CUDA error during inference on Windows RTX A4000 (WDDM, CUDA 13.4).

## Search quality (399 documents, 120 queries)

| Model | Vec R@10 | Vec nDCG@10 | Hyb R@10 | Hyb nDCG@10 | Sessions | Mail | Docs | Doc images | Multilingual | Long context |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| BM25 baseline | 0.742 | 0.608 | - | - | 0.774 | 0.464 | 0.663 | 0.564 | 0.629 | 0.378 |
| `nomic-ai/nomic-embed-text-v1.5-GGUF:F16` | 0.892 | 0.801 | 0.892 | 0.770 | 0.877 | 0.707 | 0.794 | 0.888 | 0.617 | 0.216 |
| `bartowski/granite-embedding-30m-english-GGUF:F16` | 0.892 | 0.781 | 0.883 | 0.733 | 0.942 | 0.640 | 0.736 | 0.888 | 0.534 | 0.167 |
| `yixuan-chia/snowflake-arctic-embed-xs-GGUF:F16` | 0.883 | 0.758 | 0.908 | 0.738 | 0.882 | 0.586 | 0.767 | 0.903 | 0.491 | 0.339 |
| `ggml-org/embeddinggemma-300M-GGUF:Q8_0` | 0.992 | 0.947 | 0.908 | 0.784 | 0.975 | 0.966 | 0.896 | 0.945 | 0.971 | 0.482 |
| `ggml-org/embeddinggemma-2-GGUF:Q8_0` | 0.975 | 0.931 | 0.908 | 0.788 | 0.910 | 0.988 | 0.844 | 0.982 | 0.983 | 0.344 |
| `hherb/snowflake-arctic-embed-l-v2.0-gguf:Q8_0` | 0.983 | 0.948 | 0.900 | 0.783 | 0.988 | 0.961 | 0.904 | 0.926 | 1.000 | 0.583 |
| `Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0` | 0.975 | 0.925 | 0.900 | 0.775 | 0.934 | 0.972 | 0.839 | 0.945 | 0.975 | 0.289 |
| `W4D/Nemotron-3.5-Embed-1B-GGUF:Q4_K_M` | 1.000 | 0.970 | 0.908 | 0.778 | 0.975 | 0.972 | 0.952 | 0.982 | 0.963 | 0.844 |
| `Qwen/Qwen3-Embedding-4B-GGUF:Q4_K_M` | 0.975 | 0.936 | 0.908 | 0.786 | 0.963 | 0.969 | 0.833 | 0.982 | 0.959 | 0.229 |
| `maternion/Nemotron-3.5-Embed-8B-GGUF:Q4_K_M` | 1.000 | 0.991 | 0.908 | 0.787 | 1.000 | 0.982 | 1.000 | 0.982 | 0.975 | 1.000 |

## Speed, memory, and footprint (projected 50,000-chunk first index)

| Model | Download | Dims | 100k index | Max tokens | Languages | 1 CPU core | T600 (4 GB, shared load) | T600 VRAM | A4000 (16 GB) | M4 (24 GB) | M4 RAM | M4 query p50 | CPU cores (CPU / T600 / A4000 / M4) |
|---|---:|---:|---:|---:|---|---:|---:|---:|---:|---:|---:|---:|---|
| `nomic-ai/nomic-embed-text-v1.5-GGUF:F16` | 274 MB | 768 | 307 MB | 2,048 | English | 22.5h | 6.4h | 576 MiB | 8.9m | 17.8m | 418 MiB | 6.7 ms | 0.995 / 1.000 / 0.920 / 0.029 |
| `bartowski/granite-embedding-30m-english-GGUF:F16` | 63 MB | 384 | 154 MB | 512 | English | 2.4h | 40.7m | 170 MiB | 9.2m | 3.9m | 230 MiB | 2.1 ms | 0.986 / 1.019 / 0.919 / 0.187 |
| `yixuan-chia/snowflake-arctic-embed-xs-GGUF:F16` | 46 MB | 384 | 154 MB | 512 | English | 2.3h | 38.9m | 156 MiB | 8.7m | 3.0m | 192 MiB | 2.1 ms | 0.989 / 1.013 / 0.969 / 0.165 |
| `ggml-org/embeddinggemma-300M-GGUF:Q8_0` | 334 MB | 768 | 307 MB | 2,048 | 100+ languages | 10.9h | 3.6h | 530 MiB | 8.5m | 14.5m | 624 MiB | 6.0 ms | 0.995 / 1.002 / 0.892 / 0.068 |
| `ggml-org/embeddinggemma-2-GGUF:Q8_0` | 310 MB | 768 | 307 MB | 8,192 | 100+ languages | 15.8h | 4.5h | 856 MiB | 9.4m | 21.8m | 672 MiB | 8.9 ms | 0.995 / 1.001 / 0.888 / 0.044 |
| `hherb/snowflake-arctic-embed-l-v2.0-gguf:Q8_0` | 635 MB | 1024 | 410 MB | 8,192 | 74+ languages | 30.3h | 7.0h | 794 MiB | 16.4m | 42.0m | 970 MiB | 13.9 ms | 0.995 / 1.000 / 0.979 / 0.022 |
| `Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0` | 639 MB | 1024 | 410 MB | 32,768 | 100+ languages | 38.4h | 10.4h | 1348 MiB | OOM / fail | 53.7m | 1310 MiB | 13.5 ms | 0.995 / 0.999 / — / 0.034 |
| `W4D/Nemotron-3.5-Embed-1B-GGUF:Q4_K_M` | 749 MB | 2048 | 819 MB | 32,768 | Multilingual (26+ languages) | 60.1h | 10.1h | 1496 MiB | 23.9m | 1.7h | 1219 MiB | 17.8 ms | 0.995 / 0.999 / 0.911 / 0.014 |
| `Qwen/Qwen3-Embedding-4B-GGUF:Q4_K_M` | 2.50 GB | 2560 | 1.02 GB | 32,768 | 100+ languages | 228.1h | OOM / fail | OOM | 1.3h | 7.0h | 3185 MiB | 63.4 ms | 0.994 / — / 0.881 / 0.007 |
| `maternion/Nemotron-3.5-Embed-8B-GGUF:Q4_K_M` | 4.90 GB | 4096 | 1.64 GB | 32,768 | Multilingual (26+ languages) | 468.6h | OOM / fail | OOM | 1.1h | 14.1h | 5284 MiB | 109.4 ms | 0.996 / — / 0.943 / 0.005 |

## Method and limits

The quality corpus contains 399 documents and 120 queries across the four domains, including 30 multilingual queries and six long-context queries. The domain columns report vector nDCG@10. Long-context documents contain more than 512 tokens. Recall@10 measures whether a relevant result appears in the first ten; nDCG@10 also rewards higher ranks. These small samples reflect this corpus, not every workload.

Indexing times project a 50,000-chunk archive from short runs. CPU cores are average cores used during indexing, in the hardware order shown; — means no measurement was available. The T600 runs used 100 chunks; one-core runs used 5 to 50 chunks depending on the model. Index sizes are float32 vector storage for 100,000 chunks and exclude database overhead. Query time is the median on the M4. MB and GB are decimal; MiB is binary. Peak M4 RAM includes shared CPU and GPU memory. T600 memory is peak GPU memory; A4000 GPU memory was unavailable under its Windows driver.

The CPU measurement used one AMD EPYC 7763 core. The NVIDIA T600 had 4 GB and was measured under shared GPU load from other inference processes, not at idle; it stands in for an unavailable RTX 5050. The NVIDIA RTX A4000 had 16 GB, and the Apple M4 had 24 GB of unified memory. No load was recorded for the A4000 and M4 runs. EmbeddingGemma took 3.6 hours on the T600, slower than Granite's 2.4 hours on one CPU core. Qwen3 0.6B failed with a CUDA error on the A4000 under Windows; the failure is not a quality measurement. OOM means the model did not fit or the run failed.
