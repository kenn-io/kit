#ifndef KENNEMBED_HFSHIM_H
#define KENNEMBED_HFSHIM_H

#include <stdint.h>

#ifdef _WIN32
#  ifdef KENN_HF_BUILD
#    define KENN_HF_API __declspec(dllexport)
#  else
#    define KENN_HF_API __declspec(dllimport)
#  endif
#else
#  define KENN_HF_API __attribute__((visibility("default")))
#endif

#ifdef __cplusplus
extern "C" {
#endif

// Resolve (and, unless offline != 0, download) a Hugging Face GGUF reference
// of the form "<user>/<repo>[:quant]" using llama.cpp's own libllama-common
// downloader and cache.
//
// cancel_flag is optional (may be NULL). When non-NULL, it must point to a
// caller-owned, 4-byte-aligned int32_t that remains valid for the duration of
// the call. Storing a non-zero value atomically from another thread cancels an
// in-progress download via llama.cpp's common_download_callback::is_cancelled()
// without publishing a file at the final cache path.
//
// Returns 0 on success and sets *out_path to a heap-allocated NUL-terminated
// path to the primary .gguf file. Returns non-zero on failure or cancellation
// and sets *out_err (when non-NULL) to a heap-allocated error message.
// Free returned strings with kenn_hf_free.
KENN_HF_API int kenn_hf_resolve(
    const char * hf_repo,
    int offline,
    const int32_t * cancel_flag,
    char ** out_path,
    char ** out_err);

// Return llama.cpp's active Hugging Face cache directory (hf_cache::get_cache_path()).
// Returns 0 on success and sets *out_path; returns non-zero on failure and sets *out_err.
// Free returned strings with kenn_hf_free.
KENN_HF_API int kenn_hf_cache_dir(char ** out_path, char ** out_err);

// Free a string allocated by kenn_hf_resolve or kenn_hf_cache_dir.
KENN_HF_API void kenn_hf_free(char * ptr);

#ifdef __cplusplus
}
#endif

#endif // KENNEMBED_HFSHIM_H
