---
type: Reference
title: Local embedding model comparison
description: Search quality and resource costs for local text embedding models.
generated: { by: codex/gpt-6.1-terra, at: "2026-12-17T06:12:59Z" }
---

# Local embedding model comparison

Measured on Dec 16, 2026 with `kennembed` v0.2.1 (`llama.cpp` b13171) using five real-data retrieval sets and four idle hardware configurations.

## Picks and defaults

- **CPU default: Granite 30M.** Its macro hybrid nDCG@10 is 0.846, and indexing 50,000 chunks takes 2h 28m on one CPU core. Arctic Embed XS has a nearly identical macro hybrid score and takes 2h 29m on that core.
- **GPU default: EmbeddingGemma 300M.** Compared with Granite, its macro vector nDCG@10 rises from 0.777 to 0.859, and its macro hybrid score from 0.846 to 0.879. It takes 2m 52s on the A4000 and 14m 29s on the M4. It takes 3h 39m on the T600, slower than Granite on one CPU core, so callers choosing the GPU default also need GPU indexing to be faster than the CPU default. The 1 GiB free GPU memory floor includes headroom over the measured 528–679 MiB GPU memory use.
- **Nemotron 3.5 Embed 1B** reaches 0.876 macro vector and 0.882 macro hybrid nDCG@10. Arctic Embed L v2.0 scores 0.866 and 0.886 respectively. Nemotron takes 7m 02s on the A4000 and fits the T600.
- **Nemotron 3.5 Embed 8B** has the highest macro scores, 0.897 vector and 0.895 hybrid. It takes 42m 55s on the A4000 and runs out of memory on the 4 GB T600.

BM25 alone scored 0.861, above Granite's 0.846 hybrid score, partly because the real-session queries shared vocabulary with their targets and BM25 scored 1.000 on that set. Granite remains the lightest CPU model: it takes 2.5 hours on one core, compared with 10.8 hours or more for every higher-scoring model.

The picker includes one model per hardware and quality tier: a one-core CPU default, a fast multilingual GPU default, a 4+ GB GPU tier with 32K context, and an 8+ GB GPU tier for maximum quality. Snowflake Arctic Embed L v2.0 was left out because it has 8K rather than 32K context, lower macro vector quality than Nemotron 1B (0.866 vs 0.876), and is slower on M4 than EmbeddingGemma 300M; EmbeddingGemma 2 is slower and uses more VRAM than 300M, and Qwen3 0.6B and 4B have lower macro vector scores and are slower than EmbeddingGemma 300M and Nemotron 1B, respectively.

Nomic Embed Text v1.5 remains available for legacy aliases and the paired vision model, but is not offered in the picker. EmbeddingGemma has higher macro vector and hybrid scores, while Nomic indexes faster on the A4000.

## Search quality

Each model cell shows vector nDCG@10 / hybrid nDCG@10; the BM25 row shows its baseline nDCG@10. Higher is better. The macro score weights each of the five datasets equally.

| Model | Sessions (real) | Mail (Enron) | Long docs (LongEmbed) | Multilingual (MLDR) | Doc images (DocVQA OCR) | Macro vec / hyb |
|---|---:|---:|---:|---:|---:|---:|
| BM25 baseline | 1.000 | 0.980 | 0.888 | 0.729 | 0.709 | 0.861 |
| `nomic-ai/nomic-embed-text-v1.5-GGUF:F16` | 0.937 / 0.974 | 0.977 / 0.990 | 0.908 / 0.934 | 0.666 / 0.726 | 0.577 / 0.664 | 0.813 / 0.858 |
| `bartowski/granite-embedding-30m-english-GGUF:F16` | 0.945 / 0.979 | 0.913 / 0.969 | 0.922 / 0.928 | 0.597 / 0.703 | 0.508 / 0.649 | 0.777 / 0.846 |
| `yixuan-chia/snowflake-arctic-embed-xs-GGUF:F16` | 0.925 / 0.988 | 0.958 / 0.973 | 0.904 / 0.929 | 0.532 / 0.647 | 0.597 / 0.695 | 0.783 / 0.846 |
| `ggml-org/embeddinggemma-300M-GGUF:Q8_0` | 0.966 / 0.975 | 0.965 / 0.985 | 0.920 / 0.923 | 0.842 / 0.816 | 0.603 / 0.694 | 0.859 / 0.879 |
| `ggml-org/embeddinggemma-2-GGUF:Q8_0` | 0.966 / 0.977 | 0.964 / 0.982 | 0.933 / 0.936 | 0.829 / 0.808 | 0.600 / 0.718 | 0.858 / 0.884 |
| `hherb/snowflake-arctic-embed-l-v2.0-gguf:Q8_0` | 0.977 / 0.988 | 0.990 / 0.998 | 0.907 / 0.941 | 0.828 / 0.809 | 0.629 / 0.695 | 0.866 / 0.886 |
| `Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0` | 0.939 / 0.961 | 0.962 / 0.968 | 0.951 / 0.929 | 0.815 / 0.814 | 0.574 / 0.654 | 0.848 / 0.865 |
| `W4D/Nemotron-3.5-Embed-1B-GGUF:Q4_K_M` | 0.969 / 0.983 | 0.991 / 0.986 | 0.929 / 0.934 | 0.857 / 0.805 | 0.633 / 0.701 | 0.876 / 0.882 |
| `Qwen/Qwen3-Embedding-4B-GGUF:Q4_K_M` | 0.955 / 0.969 | 0.970 / 0.974 | 0.950 / 0.940 | 0.844 / 0.809 | 0.594 / 0.687 | 0.863 / 0.876 |
| `maternion/Nemotron-3.5-Embed-8B-GGUF:Q4_K_M` | 0.977 / 1.000 | 0.988 / 0.987 | 0.971 / 0.954 | 0.879 / 0.814 | 0.669 / 0.722 | 0.897 / 0.895 |

## Speed, memory, and footprint

Indexing times project a 50,000-chunk first index. Times under an hour are rounded to seconds; longer times are rounded to minutes.

| Model | Download | Dims | 100k index | Max tokens | Languages | EPYC 7763, 1 core | CPU RAM | T600, 4 GB | T600 RAM | T600 VRAM | RTX A4000, 16 GB | A4000 RAM | A4000 VRAM delta | Apple M4, 24 GB | M4 unified RAM | M4 query p50 | CPU cores (CPU / T600 / A4000 / M4) |
|---|---:|---:|---:|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|
| `nomic-ai/nomic-embed-text-v1.5-GGUF:F16` | 274 MB | 768 | 307 MB | 2,048 | English | 22h 58m | 331 MiB | 4h 06m | 963 MiB | 580 MiB | 2m 29s | 1138 MiB | 699 MiB | 17m 49s | 420 MiB | 6.7 ms | 0.995 / 1.032 / 1.000 / 0.029 |
| `bartowski/granite-embedding-30m-english-GGUF:F16` | 63 MB | 384 | 154 MB | 512 | English | 2h 28m | 131 MiB | 21m 16s | 624 MiB | 170 MiB | 1m 02s | 885 MiB | 287 MiB | 3m 48s | 230 MiB | 2.1 ms | 0.993 / 1.043 / 1.130 / 0.168 |
| `yixuan-chia/snowflake-arctic-embed-xs-GGUF:F16` | 46 MB | 384 | 154 MB | 512 | English | 2h 29m | 101 MiB | 20m 23s | 605 MiB | 158 MiB | 0m 56s | 854 MiB | 273 MiB | 3m 01s | 197 MiB | 2.1 ms | 0.992 / 1.047 / 1.550 / 0.167 |
| `ggml-org/embeddinggemma-300M-GGUF:Q8_0` | 334 MB | 768 | 307 MB | 2,048 | 100+ languages | 10h 50m | 467 MiB | 3h 39m | 1306 MiB | 528 MiB | 2m 52s | 1291 MiB | 679 MiB | 14m 29s | 626 MiB | 5.7 ms | 0.995 / 1.015 / 1.000 / 0.063 |
| `ggml-org/embeddinggemma-2-GGUF:Q8_0` | 310 MB | 768 | 307 MB | 8,192 | 100+ languages | 16h 00m | 542 MiB | 3h 57m | 1445 MiB | 858 MiB | 3m 21s | 1506 MiB | 973 MiB | 21m 45s | 678 MiB | 8.7 ms | 0.994 / 1.017 / 0.930 / 0.043 |
| `hherb/snowflake-arctic-embed-l-v2.0-gguf:Q8_0` | 635 MB | 1024 | 410 MB | 8,192 | 74+ languages | 36h 23m | 838 MiB | 4h 12m | 1236 MiB | 804 MiB | 5m 35s | 1550 MiB | 923 MiB | 41m 57s | 979 MiB | 13.4 ms | 0.995 / 1.032 / 1.000 / 0.020 |
| `Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0` | 639 MB | 1024 | 410 MB | 32,768 | 100+ languages | 39h 36m | 970 MiB | 7h 10m | 1242 MiB | 1348 MiB | 5m 12s | 1426 MiB | 1489 MiB | 53m 43s | 1319 MiB | 13.4 ms | 0.997 / 1.000 / 0.980 / 0.037 |
| `W4D/Nemotron-3.5-Embed-1B-GGUF:Q4_K_M` | 749 MB | 2048 | 819 MB | 32,768 | Multilingual (26+ languages) | 60h 07m | 1393 MiB | 10h 36m | 1391 MiB | 1506 MiB | 7m 02s | 1705 MiB | 1635 MiB | 1h 39m | 1232 MiB | 18.4 ms | 0.996 / 1.020 / 0.980 / 0.015 |
| `Qwen/Qwen3-Embedding-4B-GGUF:Q4_K_M` | 2.50 GB | 2560 | 1.02 GB | 32,768 | 100+ languages | 219h 51m | 4503 MiB | 31h 35m | 2834 MiB | 3680 MiB | 23m 59s | 3247 MiB | 3815 MiB | 6h 58m | 3220 MiB | 63.4 ms | 0.995 / 0.999 / 1.000 / 0.008 |
| `maternion/Nemotron-3.5-Embed-8B-GGUF:Q4_K_M` | 4.90 GB | 4096 | 1.64 GB | 32,768 | Multilingual (26+ languages) | 484h 29m | 8499 MiB | OOM | — | OOM | 42m 55s | 5733 MiB | 6415 MiB | 14h 06m | 5284 MiB | 109.4 ms | 0.996 / — / 1.000 / 0.005 |

## Method and limits

The datasets contain 1,000 coding sessions and 60 queries, 500 Enron emails and 60 queries, 134 LongEmbed documents and 50 queries, 540 MLDR documents and 240 queries across six languages, and 420 DocVQA OCR documents and 60 queries. Results reflect these samples and may differ on other workloads. Document vector scores use the best chunk; hybrid search combines vector and BM25 document ranks using reciprocal rank fusion. nDCG@10 rewards relevant results ranked higher.

The T600 used 100 chunks per run; CPU runs used 5 to 50 depending on the model. Index sizes are float32 vector storage for 100,000 chunks and exclude database overhead. Query p50 is the median on the M4. CPU cores are average cores used during indexing, in the order shown; — means no measurement. MB and GB are decimal; MiB is binary. CPU, T600, and A4000 RAM are peak system RAM used by the process; — means no measurement. T600 VRAM is peak GPU memory. A4000 VRAM is the peak increase over the 2,651 MiB desktop baseline. M4 RAM includes shared CPU and GPU memory.

The EPYC 7763 run was pinned to one CPU core, with other processes using less than 0.6% of that core. The T600 had at most 3% utilization and no other GPU processes before each run. The A4000 had 0% pre-run GPU utilization and 81–97% CPU idle. The M4 had no other inference processes. The RTX 5050 was not installed when measured. OOM means the model ran out of memory.
