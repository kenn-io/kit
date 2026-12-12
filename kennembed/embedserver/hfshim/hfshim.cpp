#define KENN_HF_BUILD
#include "hfshim.h"

#include "arg.h"
#include "common.h"
#include "download.h"
#include "hf-cache.h"

#include <atomic>
#include <cctype>
#include <cstddef>
#include <cstdlib>
#include <cstring>
#include <exception>
#include <regex>
#include <string>

#ifdef _MSC_VER
#include <intrin.h>
#endif

// The purego bindings in llama.go pass these structures by value. Fail the
// native build on each target if the pinned llama.h changes their layout.
static_assert(sizeof(llama_model_params) == 80);
static_assert(offsetof(llama_model_params, devices) == 0);
static_assert(offsetof(llama_model_params, tensor_buft_overrides) == 8);
static_assert(offsetof(llama_model_params, n_gpu_layers) == 16);
static_assert(sizeof(llama_context_params) == 176);
static_assert(offsetof(llama_context_params, n_ctx) == 0);
static_assert(offsetof(llama_context_params, n_batch) == 4);
static_assert(offsetof(llama_context_params, n_ubatch) == 8);
static_assert(offsetof(llama_context_params, n_seq_max) == 12);
static_assert(offsetof(llama_context_params, n_threads) == 28);
static_assert(offsetof(llama_context_params, n_threads_batch) == 32);
static_assert(offsetof(llama_context_params, pooling_type) == 44);
static_assert(offsetof(llama_context_params, embeddings) == 144);
static_assert(offsetof(llama_context_params, offload_kqv) == 145);
static_assert(offsetof(llama_context_params, kv_unified) == 149);
static_assert(sizeof(llama_batch) == 56);
static_assert(offsetof(llama_batch, n_tokens) == 0);
static_assert(offsetof(llama_batch, token) == 8);
static_assert(offsetof(llama_batch, embd) == 16);
static_assert(offsetof(llama_batch, pos) == 24);
static_assert(offsetof(llama_batch, n_seq_id) == 32);
static_assert(offsetof(llama_batch, seq_id) == 40);
static_assert(offsetof(llama_batch, logits) == 48);
static_assert(sizeof(llama_model_tensor_buft_override) == 16);
static_assert(offsetof(llama_model_tensor_buft_override, pattern) == 0);
static_assert(offsetof(llama_model_tensor_buft_override, buft) == 8);

namespace {

bool is_cancel_flag_set(const int32_t * flag) {
    if (flag == nullptr) {
        return false;
    }
#if defined(_MSC_VER)
    static_assert(sizeof(int) == sizeof(int32_t), "int must be 32-bit");
    const int v = __iso_volatile_load32(reinterpret_cast<const volatile int *>(flag));
    std::atomic_thread_fence(std::memory_order_acquire);
    return v != 0;
#else
    return __atomic_load_n(flag, __ATOMIC_ACQUIRE) != 0;
#endif
}

// cancel_callback bridges a caller-owned atomic int32 cancel flag to
// llama.cpp's common_download_callback interface. All methods are stateless
// and thread-safe for concurrent split-GGUF download tasks.
class cancel_callback final : public common_download_callback {
public:
    explicit cancel_callback(const int32_t * flag) : flag_(flag) {}

    void on_start(const common_download_progress &) override {}
    void on_update(const common_download_progress &) override {}
    void on_done(const common_download_progress &, bool) override {}

    bool is_cancelled() const override {
        return is_cancel_flag_set(flag_);
    }

private:
    const int32_t * flag_;
};

char * dup_cstr(const std::string & s) {
    char * buf = static_cast<char *>(std::malloc(s.size() + 1));
    if (buf == nullptr) {
        return nullptr;
    }
    std::memcpy(buf, s.data(), s.size());
    buf[s.size()] = '\0';
    return buf;
}

void set_out(char ** slot, const std::string & value) {
    if (slot != nullptr) {
        *slot = dup_cstr(value);
    }
}

bool is_truthy_env(const std::string & raw) {
    std::string s;
    s.reserve(raw.size());
    for (unsigned char c : raw) {
        if (!std::isspace(c)) {
            s.push_back(static_cast<char>(std::tolower(c)));
        }
    }
    return s == "1" || s == "true" || s == "yes" || s == "y" || s == "on";
}

// Return the declared shard count for a split GGUF path ("...-00001-of-0000N.gguf"),
// or 1 for a single-file GGUF.
int split_count_from_path(const std::string & path) {
    static const std::regex re_split(R"(.*-[0-9]{5}-of-([0-9]{5})\.gguf$)", std::regex::icase);
    std::smatch m;
    if (std::regex_match(path, m, re_split)) {
        return std::stoi(m[1].str());
    }
    return 1;
}

} // namespace

extern "C" {

KENN_HF_API int kenn_hf_resolve(
    const char * hf_repo,
    int offline,
    const int32_t * cancel_flag,
    char ** out_path,
    char ** out_err) {
    if (out_path != nullptr) {
        *out_path = nullptr;
    }
    if (out_err != nullptr) {
        *out_err = nullptr;
    }
    if (hf_repo == nullptr || *hf_repo == '\0') {
        set_out(out_err, "HF model reference is empty");
        return 1;
    }
    if (out_path == nullptr) {
        set_out(out_err, "out_path is null");
        return 1;
    }
    if (is_cancel_flag_set(cancel_flag)) {
        set_out(out_err, "HF model download cancelled");
        return 1;
    }

    try {
        common_params params;
        params.model.hf_repo = hf_repo;
        params.hf_token      = common_get_env("HF_TOKEN");
        params.no_mmproj     = true;
        params.offline       = (offline != 0) || is_truthy_env(common_get_env("LLAMA_ARG_OFFLINE"));

        common_models_handler handler = common_models_handler_init(params, LLAMA_EXAMPLE_EMBEDDING);
        if (is_cancel_flag_set(cancel_flag)) {
            set_out(out_err, "HF model download cancelled");
            return 1;
        }
        if (common_models_handler_is_preset_repo(handler)) {
            set_out(out_err, std::string("HF repository is a preset repository, not a GGUF model: ") + hf_repo);
            return 1;
        }
        if (handler.plan.model_files.empty() || handler.plan.primary.path.empty()) {
            if (params.offline) {
                set_out(out_err, std::string("model not found in cache (offline): ") + hf_repo);
            } else {
                set_out(out_err, std::string("no matching GGUF model found in repository: ") + hf_repo);
            }
            return 1;
        }

        const int expected_splits = split_count_from_path(handler.plan.primary.path);
        if (expected_splits > 1 && handler.plan.model_files.size() < static_cast<size_t>(expected_splits)) {
            set_out(out_err, std::string("incomplete split GGUF (found ") +
                    std::to_string(handler.plan.model_files.size()) + " of " +
                    std::to_string(expected_splits) + " parts): " + hf_repo);
            return 1;
        }

        cancel_callback cb(cancel_flag);
        common_models_handler_apply(handler, params, cancel_flag != nullptr ? &cb : nullptr);
        if (is_cancel_flag_set(cancel_flag)) {
            set_out(out_err, "HF model download cancelled");
            return 1;
        }
        if (params.model.path.empty()) {
            set_out(out_err, std::string("failed to resolve model path for: ") + hf_repo);
            return 1;
        }

        char * resolved = dup_cstr(params.model.path);
        if (resolved == nullptr) {
            set_out(out_err, "out of memory");
            return 1;
        }
        *out_path = resolved;
        return 0;
    } catch (const std::exception & e) {
        if (is_cancel_flag_set(cancel_flag)) {
            set_out(out_err, "HF model download cancelled");
        } else {
            set_out(out_err, e.what());
        }
        return 1;
    } catch (...) {
        if (is_cancel_flag_set(cancel_flag)) {
            set_out(out_err, "HF model download cancelled");
        } else {
            set_out(out_err, "unknown error resolving HF model");
        }
        return 1;
    }
}

KENN_HF_API int kenn_hf_cache_dir(char ** out_path, char ** out_err) {
    if (out_path != nullptr) {
        *out_path = nullptr;
    }
    if (out_err != nullptr) {
        *out_err = nullptr;
    }
    if (out_path == nullptr) {
        set_out(out_err, "out_path is null");
        return 1;
    }
    try {
        char * resolved = dup_cstr(hf_cache::get_cache_path());
        if (resolved == nullptr) {
            set_out(out_err, "out of memory");
            return 1;
        }
        *out_path = resolved;
        return 0;
    } catch (const std::exception & e) {
        set_out(out_err, e.what());
        return 1;
    } catch (...) {
        set_out(out_err, "unknown error querying HF cache directory");
        return 1;
    }
}

KENN_HF_API void kenn_hf_free(char * ptr) {
    std::free(ptr);
}

} // extern "C"
