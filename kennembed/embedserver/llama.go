//go:build linux || (darwin && arm64) || windows

package embedserver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// LP64/LLP64 ABI layouts and enum values from include/llama.h,
// ggml/include/ggml-backend.h, and ggml/include/ggml.h of the pinned llama.cpp
// release (b13171), shared by linux/amd64, linux/arm64, darwin/arm64,
// windows/amd64, and windows/arm64.
const (
	// struct llama_model_params
	llamaModelParamsSize = 80 // sizeof(struct llama_model_params)
	modelDevices         = 0  // ggml_backend_dev_t *devices
	modelTensorOverrides = 8  // const struct llama_model_tensor_buft_override *tensor_buft_overrides
	modelNGPULayers      = 16 // int32_t n_gpu_layers

	// struct llama_context_params
	llamaContextParamsSize = 176 // sizeof(struct llama_context_params)
	contextNCtx            = 0   // uint32_t n_ctx
	contextNBatch          = 4   // uint32_t n_batch
	contextNUBatch         = 8   // uint32_t n_ubatch
	contextNSeqMax         = 12  // uint32_t n_seq_max
	contextNThreads        = 28  // int32_t n_threads
	contextNThreadsBatch   = 32  // int32_t n_threads_batch
	contextPoolingType     = 44  // enum llama_pooling_type pooling_type
	contextEmbeddings      = 144 // bool embeddings
	contextOffloadKQV      = 145 // bool offload_kqv
	contextKVUnified       = 149 // bool kv_unified

	// enum llama_pooling_type
	llamaPoolingUnspecified = -1 // LLAMA_POOLING_TYPE_UNSPECIFIED
	llamaPoolingNone        = 0  // LLAMA_POOLING_TYPE_NONE
	llamaPoolingMean        = 1  // LLAMA_POOLING_TYPE_MEAN
	llamaPoolingCLS         = 2  // LLAMA_POOLING_TYPE_CLS
	llamaPoolingLast        = 3  // LLAMA_POOLING_TYPE_LAST
	llamaPoolingRank        = 4  // LLAMA_POOLING_TYPE_RANK

	// enum ggml_backend_dev_type
	ggmlDeviceCPU  = 0 // GGML_BACKEND_DEVICE_TYPE_CPU
	ggmlDeviceGPU  = 1 // GGML_BACKEND_DEVICE_TYPE_GPU
	ggmlDeviceIGPU = 2 // GGML_BACKEND_DEVICE_TYPE_IGPU

	// enum ggml_log_level
	ggmlLogWarn  = 3 // GGML_LOG_LEVEL_WARN
	ggmlLogError = 4 // GGML_LOG_LEVEL_ERROR

	llamaCUDABackend     = "CUDA"
	llamaCUDABatchTokens = 1536

	// Start small even when a GGUF declares hundreds of thousands of tokens.
	// Workers grow independently as longer inputs arrive.
	llamaInitialTokens = 2048
)

// llamaModelParams is an opaque value-passed struct llama_model_params.
// uint64 elements guarantee 8-byte alignment for pointer fields.
type llamaModelParams struct {
	raw [llamaModelParamsSize / 8]uint64
}

// llamaContextParams is an opaque value-passed struct llama_context_params.
type llamaContextParams struct {
	raw [llamaContextParamsSize / 8]uint64
}

// llamaBatch matches struct llama_batch in include/llama.h.
// The blank field preserves the C layout for embd.
type llamaBatch struct {
	tokenCount int32    // int32_t n_tokens (+4 bytes LP64 padding)
	token      *int32   // llama_token *token
	_          *float32 // float *embd
	position   *int32   // llama_pos *pos
	seqCount   *int32   // int32_t *n_seq_id
	seqID      **int32  // llama_seq_id **seq_id
	outputs    *int8    // int8_t *logits (1 marks a token for pooling)
}

// llamaTensorOverride matches struct llama_model_tensor_buft_override in include/llama.h.
type llamaTensorOverride struct {
	pattern *byte   // const char *pattern
	buffer  uintptr // ggml_backend_buffer_type_t buft
}

// llamaDevice identifies one ggml device (GPU or CPU) and its backend name.
type llamaDevice struct {
	handle  uintptr
	name    string
	backend string
	buffer  uintptr
	isCPU   bool
	reason  error
}

func (p *llamaModelParams) setInt32(offset uintptr, v int32) {
	*(*int32)(unsafe.Add(unsafe.Pointer(&p.raw), offset)) = v
}

func (p *llamaModelParams) setPointer(offset uintptr, v unsafe.Pointer) {
	*(*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(&p.raw), offset)) = v
}

func (p *llamaContextParams) setUint32(offset uintptr, v uint32) {
	*(*uint32)(unsafe.Add(unsafe.Pointer(&p.raw), offset)) = v
}

func (p *llamaContextParams) setInt32(offset uintptr, v int32) {
	*(*int32)(unsafe.Add(unsafe.Pointer(&p.raw), offset)) = v
}

func (p *llamaContextParams) setBool(offset uintptr, v bool) {
	*(*bool)(unsafe.Add(unsafe.Pointer(&p.raw), offset)) = v
}

func (p *llamaContextParams) getUint32(offset uintptr) uint32 {
	return *(*uint32)(unsafe.Add(unsafe.Pointer(&p.raw), offset))
}

func (p *llamaContextParams) getInt32(offset uintptr) int32 {
	return *(*int32)(unsafe.Add(unsafe.Pointer(&p.raw), offset))
}

func (p *llamaContextParams) getBool(offset uintptr) bool {
	return *(*bool)(unsafe.Add(unsafe.Pointer(&p.raw), offset))
}

// libraryOps holds dynamic library open and close functions so backend
// dependency preloading can be tested without real OS DLL handles.
type libraryOps struct {
	open  func(string) (uintptr, error)
	close func(uintptr) error
}

// llamaAPI holds llama.cpp, which stays loaded for the life of the process:
// ggml registers its backends globally, and GPU drivers may not unload.
type llamaAPI struct {
	dir string

	backendMu      sync.Mutex
	loadedBackends map[string]bool
	backendDeps    []uintptr
	backendGOOS    string
	backendLibOps  libraryOps

	// C signatures from ggml/include/ggml-backend.h and include/llama.h.
	loadBackend     func(string) uintptr                                         // ggml_backend_reg_t ggml_backend_load(const char *)
	deviceCount     func() uintptr                                               // size_t ggml_backend_dev_count(void)
	device          func(uintptr) uintptr                                        // ggml_backend_dev_t ggml_backend_dev_get(size_t)
	deviceType      func(uintptr) int32                                          // enum ggml_backend_dev_type ggml_backend_dev_type(ggml_backend_dev_t)
	deviceDescribe  func(uintptr) string                                         // const char *ggml_backend_dev_description(ggml_backend_dev_t)
	deviceBuffer    func(uintptr) uintptr                                        // ggml_backend_buffer_type_t ggml_backend_dev_buffer_type(ggml_backend_dev_t)
	deviceReg       func(uintptr) uintptr                                        // ggml_backend_reg_t ggml_backend_dev_backend_reg(ggml_backend_dev_t)
	regName         func(uintptr) string                                         // const char *ggml_backend_reg_name(ggml_backend_reg_t)
	modelDefaults   func() llamaModelParams                                      // struct llama_model_params llama_model_default_params(void)
	contextDefaults func() llamaContextParams                                    // struct llama_context_params llama_context_default_params(void)
	loadModel       func(string, llamaModelParams) uintptr                       // struct llama_model *llama_model_load_from_file(const char *, struct llama_model_params)
	initContext     func(uintptr, llamaContextParams) uintptr                    // struct llama_context *llama_init_from_model(struct llama_model *, struct llama_context_params)
	modelVocab      func(uintptr) uintptr                                        // const struct llama_vocab *llama_model_get_vocab(const struct llama_model *)
	ctxTrain        func(uintptr) int32                                          // int32_t llama_model_n_ctx_train(const struct llama_model *)
	outputWidth     func(uintptr) int32                                          // int32_t llama_model_n_embd_out(const struct llama_model *)
	modelMeta       func(uintptr, string, *byte, uintptr) int32                  // int32_t llama_model_meta_val_str(const struct llama_model *, const char *, char *, size_t)
	hasEncoder      func(uintptr) bool                                           // bool llama_model_has_encoder(const struct llama_model *)
	hasDecoder      func(uintptr) bool                                           // bool llama_model_has_decoder(const struct llama_model *)
	poolingType     func(uintptr) int32                                          // enum llama_pooling_type llama_pooling_type(const struct llama_context *)
	getCausalAttn   func(uintptr) bool                                           // bool llama_get_causal_attn(const struct llama_context *)
	getMemory       func(uintptr) uintptr                                        // llama_memory_t llama_get_memory(const struct llama_context *)
	memoryClear     func(uintptr, bool)                                          // void llama_memory_clear(llama_memory_t, bool)
	freeContext     func(uintptr)                                                // void llama_free(struct llama_context *)
	freeModel       func(uintptr)                                                // void llama_model_free(struct llama_model *)
	encode          func(uintptr, llamaBatch) int32                              // int32_t llama_encode(struct llama_context *, struct llama_batch)
	decode          func(uintptr, llamaBatch) int32                              // int32_t llama_decode(struct llama_context *, struct llama_batch)
	sequenceEmbed   func(uintptr, int32) unsafe.Pointer                          // float *llama_get_embeddings_seq(struct llama_context *, llama_seq_id)
	tokenize        func(uintptr, *byte, int32, *int32, int32, bool, bool) int32 // int32_t llama_tokenize(...)
	vocabBOS        func(uintptr) int32                                          // llama_token llama_vocab_bos(const struct llama_vocab *)
	vocabEOS        func(uintptr) int32                                          // llama_token llama_vocab_eos(const struct llama_vocab *)
	vocabSEP        func(uintptr) int32                                          // llama_token llama_vocab_sep(const struct llama_vocab *)

	logMu sync.Mutex
	// logTail keeps recent warnings and errors to explain failed loads.
	logTail []string
}

var (
	// llamaMu guards llamaLoaded. A successful load lasts for the process; a
	// failed one is retried, since it fails before initializing anything.
	llamaMu     sync.Mutex
	llamaLoaded *llamaAPI
)

// errLlamaUnavailable marks a host where llama.cpp cannot run: its files are
// missing or do not load, or ggml finds no device. Other failures are defects.
var errLlamaUnavailable = errors.New("llama.cpp unavailable")

// errNotEmbeddingModel marks a valid GGUF that cannot produce sequence
// embeddings (pooling type NONE or RANK, or encoder-decoder).
var errNotEmbeddingModel = errors.New("not an embedding model")

// loadLlama loads llama.cpp from dir once per process and registers ggml's
// backends found there.
func loadLlama(dir string) (*llamaAPI, error) {
	dir = filepath.Clean(dir)
	llamaMu.Lock()
	defer llamaMu.Unlock()
	if llamaLoaded == nil {
		api, err := openLlamaAPI(dir)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errLlamaUnavailable, err)
		}
		llamaLoaded = api
	}
	if llamaLoaded.dir != dir {
		return nil, fmt.Errorf("%w: already loaded from %s", errLlamaUnavailable, llamaLoaded.dir)
	}
	return llamaLoaded, nil
}

func openLlamaAPI(dir string) (*llamaAPI, error) {
	library, err := openLibrary(filepath.Join(dir, llamaLibrary))
	if err != nil {
		return nil, fmt.Errorf("load llama.cpp: %w", err)
	}
	l := &llamaAPI{
		dir:            dir,
		loadedBackends: make(map[string]bool),
	}
	var (
		// Init-only C signatures from include/llama.h and ggml/include/ggml-backend.h.
		backendInit  func()                 // void llama_backend_init(void)
		setLog       func(uintptr, uintptr) // void llama_log_set(ggml_log_callback, void *)
		loadBackends func(string)           // void ggml_backend_load_all_from_path(const char *)
		missing      error
	)
	// dlsym on the llama.cpp handle also searches libggml and libggml-base on
	// Unix. On Windows, GetProcAddress only searches the target DLL, so load
	// ggml.dll and ggml-base.dll for ggml_* symbols when needed.
	var ggmlLib, ggmlBaseLib uintptr
	lookupGGML := func(name string) (uintptr, error) {
		if ggmlLib == 0 {
			ggmlLib, _ = openLibrary(filepath.Join(dir, "ggml.dll"))
		}
		if ggmlLib != 0 {
			if addr, err := librarySymbol(ggmlLib, name); err == nil {
				return addr, nil
			}
		}
		if ggmlBaseLib == 0 {
			ggmlBaseLib, _ = openLibrary(filepath.Join(dir, "ggml-base.dll"))
		}
		if ggmlBaseLib != 0 {
			return librarySymbol(ggmlBaseLib, name)
		}
		return 0, fmt.Errorf("symbol %s not found in ggml DLLs", name)
	}
	for _, symbol := range []struct {
		fn   any
		name string
	}{
		{&backendInit, "llama_backend_init"},
		{&setLog, "llama_log_set"},
		{&l.loadBackend, "ggml_backend_load"},
		{&loadBackends, "ggml_backend_load_all_from_path"},
		{&l.deviceCount, "ggml_backend_dev_count"},
		{&l.device, "ggml_backend_dev_get"},
		{&l.deviceType, "ggml_backend_dev_type"},
		{&l.deviceDescribe, "ggml_backend_dev_description"},
		{&l.deviceBuffer, "ggml_backend_dev_buffer_type"},
		{&l.deviceReg, "ggml_backend_dev_backend_reg"},
		{&l.regName, "ggml_backend_reg_name"},
		{&l.modelDefaults, "llama_model_default_params"},
		{&l.contextDefaults, "llama_context_default_params"},
		{&l.loadModel, "llama_model_load_from_file"},
		{&l.initContext, "llama_init_from_model"},
		{&l.modelVocab, "llama_model_get_vocab"},
		{&l.ctxTrain, "llama_model_n_ctx_train"},
		{&l.outputWidth, "llama_model_n_embd_out"},
		{&l.modelMeta, "llama_model_meta_val_str"},
		{&l.hasEncoder, "llama_model_has_encoder"},
		{&l.hasDecoder, "llama_model_has_decoder"},
		{&l.poolingType, "llama_pooling_type"},
		{&l.getCausalAttn, "llama_get_causal_attn"},
		{&l.getMemory, "llama_get_memory"},
		{&l.memoryClear, "llama_memory_clear"},
		{&l.freeContext, "llama_free"},
		{&l.freeModel, "llama_model_free"},
		{&l.encode, "llama_encode"},
		{&l.decode, "llama_decode"},
		{&l.sequenceEmbed, "llama_get_embeddings_seq"},
		{&l.tokenize, "llama_tokenize"},
		{&l.vocabBOS, "llama_vocab_bos"},
		{&l.vocabEOS, "llama_vocab_eos"},
		{&l.vocabSEP, "llama_vocab_sep"},
	} {
		address, err := librarySymbol(library, symbol.name)
		if err != nil && runtime.GOOS == "windows" && strings.HasPrefix(symbol.name, "ggml_") {
			address, err = lookupGGML(symbol.name)
		}
		if err != nil {
			missing = errors.Join(missing, err)
			continue
		}
		purego.RegisterFunc(symbol.fn, address)
	}
	if missing != nil {
		if ggmlBaseLib != 0 {
			missing = errors.Join(missing, closeLibrary(ggmlBaseLib))
		}
		if ggmlLib != 0 {
			missing = errors.Join(missing, closeLibrary(ggmlLib))
		}
		return nil, errors.Join(fmt.Errorf("load llama.cpp: %w", missing), closeLibrary(library))
	}
	// llama.cpp logs model metadata to stderr by default. Keep only warnings
	// and errors, to explain a failed load.
	setLog(purego.NewCallback(l.log), 0)
	backendInit()
	loadBackends(dir)
	return l, nil
}

func (l *llamaAPI) targetGOOS() string {
	if l.backendGOOS != "" {
		return l.backendGOOS
	}
	return runtime.GOOS
}

func (l *llamaAPI) libOps() libraryOps {
	ops := l.backendLibOps
	if ops.open == nil {
		ops.open = openLibrary
	}
	if ops.close == nil {
		ops.close = closeLibrary
	}
	return ops
}

// loadBackendLibrary loads an external ggml backend shared library (such as
// packs/llama-cuda/libggml-cuda.so or ggml-cuda.dll) into ggml's global
// backend registry once per process.
func (l *llamaAPI) loadBackendLibrary(path string) error {
	clean := filepath.Clean(path)
	l.backendMu.Lock()
	defer l.backendMu.Unlock()
	if l.loadedBackends[clean] {
		return nil
	}
	if l.loadBackend == nil {
		return fmt.Errorf("%w: ggml_backend_load unavailable", errLlamaUnavailable)
	}
	ops := l.libOps()
	var deps []uintptr
	if l.targetGOOS() == "windows" {
		var err error
		deps, err = preloadLlamaBackendDeps(clean, ops)
		if err != nil {
			return fmt.Errorf("%w: %w", errLlamaUnavailable, err)
		}
	}
	reg := l.loadBackend(clean)
	if reg == 0 {
		var closeErr error
		for _, h := range slices.Backward(deps) {
			closeErr = errors.Join(closeErr, ops.close(h))
		}
		return fmt.Errorf("%w: %w", errLlamaUnavailable, errors.Join(l.errorWithLog("load llama.cpp backend %s", filepath.Base(clean)), closeErr))
	}
	if l.loadedBackends == nil {
		l.loadedBackends = make(map[string]bool)
	}
	l.loadedBackends[clean] = true
	l.backendDeps = append(l.backendDeps, deps...)
	return nil
}

// preloadLlamaBackendDeps preloads sibling CUDA runtime DLLs in backendPath's
// directory on Windows so ggml's LoadLibraryW call resolves them from the
// loaded-module table without altering the process DLL search path. On Linux,
// libggml-cuda.so and libcublas.so.* use RUNPATH=$ORIGIN.
func preloadLlamaBackendDeps(backendPath string, ops libraryOps) ([]uintptr, error) {
	dir := filepath.Dir(backendPath)
	self := strings.ToLower(filepath.Base(backendPath))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		lower := strings.ToLower(name)
		if lower == self || !strings.HasSuffix(lower, ".dll") {
			continue
		}
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(cmp.Compare(windowsDLLLoadOrder(a), windowsDLLLoadOrder(b)), cmp.Compare(a, b))
	})
	var handles []uintptr
	for _, name := range names {
		h, err := ops.open(filepath.Join(dir, name))
		if err != nil {
			for _, prev := range slices.Backward(handles) {
				err = errors.Join(err, ops.close(prev))
			}
			return nil, fmt.Errorf("preload %s: %w", name, err)
		}
		handles = append(handles, h)
	}
	return handles, nil
}

func windowsDLLLoadOrder(name string) int {
	lower := strings.ToLower(name)
	switch {
	case strings.HasPrefix(lower, "cudart"):
		return 0
	case strings.HasPrefix(lower, "cublaslt"):
		return 1
	case strings.HasPrefix(lower, "cublas"):
		return 2
	default:
		return 3
	}
}

func (l *llamaAPI) selectGPU(regName, backend string) (llamaDevice, error) {
	if backend == "" {
		backend = llamaBackend
	}
	if regName == "" {
		regName = llamaRegName
	}
	if l.deviceCount == nil || l.device == nil || l.deviceType == nil {
		return llamaDevice{}, fmt.Errorf("%w: ggml found no %s GPU", errLlamaUnavailable, backend)
	}
	matchBackend := func(d uintptr) bool {
		if l.deviceReg == nil || l.regName == nil {
			return backend == llamaBackend
		}
		reg := l.deviceReg(d)
		if reg == 0 {
			return false
		}
		return strings.EqualFold(strings.TrimSpace(l.regName(reg)), regName)
	}
	d := selectLlamaGPU(l.deviceCount(), l.device, l.deviceType, matchBackend)
	if d == 0 {
		return llamaDevice{}, fmt.Errorf("%w: ggml found no %s GPU", errLlamaUnavailable, backend)
	}
	name := ""
	if l.deviceDescribe != nil {
		name = strings.TrimSpace(l.deviceDescribe(d))
	}
	if name == "" {
		name = backend
	}
	var buffer uintptr
	if l.deviceBuffer != nil {
		buffer = l.deviceBuffer(d)
	}
	return llamaDevice{
		handle:  d,
		name:    name,
		backend: backend,
		buffer:  buffer,
	}, nil
}

func (l *llamaAPI) selectCPU(reason error) (llamaDevice, error) {
	if l.deviceCount == nil || l.device == nil || l.deviceType == nil {
		return llamaDevice{}, fmt.Errorf("%w: ggml found no CPU device", errLlamaUnavailable)
	}
	var handle uintptr
	for i := range l.deviceCount() {
		d := l.device(i)
		if d != 0 && l.deviceType(d) == ggmlDeviceCPU {
			handle = d
			break
		}
	}
	if handle == 0 {
		return llamaDevice{}, fmt.Errorf("%w: ggml found no CPU device", errLlamaUnavailable)
	}
	name := "CPU"
	if l.deviceDescribe != nil {
		if desc := strings.TrimSpace(l.deviceDescribe(handle)); desc != "" {
			name = desc
		}
	}
	return llamaDevice{
		handle:  handle,
		name:    name,
		backend: "CPU",
		isCPU:   true,
		reason:  reason,
	}, nil
}

// selectLlamaGPU returns the first discrete GPU matching allow, or the first
// integrated GPU when no discrete one is present. CPU, software, and
// accelerator devices are ignored.
func selectLlamaGPU(count uintptr, get func(uintptr) uintptr, kind func(uintptr) int32, allow func(uintptr) bool) uintptr {
	var integrated uintptr
	for i := range count {
		d := get(i)
		if d == 0 || (allow != nil && !allow(d)) {
			continue
		}
		switch kind(d) {
		case ggmlDeviceGPU:
			return d
		case ggmlDeviceIGPU:
			if integrated == 0 {
				integrated = d
			}
		}
	}
	return integrated
}

func (l *llamaAPI) log(level uintptr, text *byte, _ uintptr) uintptr {
	// C passes enum ggml_log_level as a 32-bit int; upper register bits are
	// unspecified on arm64.
	if int32(level) != ggmlLogWarn && int32(level) != ggmlLogError || text == nil {
		return 0
	}
	line := strings.TrimSpace(cString(text))
	if line == "" {
		return 0
	}
	l.logMu.Lock()
	defer l.logMu.Unlock()
	l.logTail = append(l.logTail, line)
	if len(l.logTail) > 8 {
		l.logTail = l.logTail[len(l.logTail)-8:]
	}
	return 0
}

// lastLog returns recent llama.cpp warnings and errors, oldest first.
func (l *llamaAPI) lastLog() string {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	return strings.Join(l.logTail, "; ")
}

func (l *llamaAPI) errorWithLog(format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	if detail := l.lastLog(); detail != "" {
		return fmt.Errorf("%s: %s", msg, detail)
	}
	return errors.New(msg)
}

func llamaPoolingName(p int32) string {
	switch p {
	case llamaPoolingUnspecified:
		return "UNSPECIFIED"
	case llamaPoolingNone:
		return "NONE"
	case llamaPoolingMean:
		return "MEAN"
	case llamaPoolingCLS:
		return "CLS"
	case llamaPoolingLast:
		return "LAST"
	case llamaPoolingRank:
		return "RANK"
	default:
		return fmt.Sprintf("UNKNOWN(%d)", p)
	}
}

// llamaText runs any GGUF text embedding model with llama.cpp on a GPU or CPU.
type llamaText struct {
	api        *llamaAPI
	device     llamaDevice
	model      uintptr
	vocab      uintptr
	dims       int
	shortening shorteningRecipe
	maxTokens  int
	params     llamaContextParams
	batchCap   int
	pooling    int32
	useEncode  bool
	bosToken   int32
	eosToken   int32
	sepToken   int32
	// idle holds the contexts not running a batch. Two on GPU let the CPU
	// prepare one batch while the GPU runs the other; CPU uses one context so
	// thread pools do not oversubscribe cores.
	idle     chan *llamaContext
	contexts []*llamaContext
}

// llamaContexts matches batchWorkers, so every GPU worker gets a context.
const llamaContexts = batchWorkers

// llamaContext is one llama_context with its pinned batch buffers.
type llamaContext struct {
	handle    uintptr
	pinner    runtime.Pinner
	tokens    []int32
	positions []int32
	seqIDs    []int32
	seqIDPtrs []*int32
	seqCounts []int32
	outputs   []int8
}

func newLlamaContext(handle uintptr, capacity int) *llamaContext {
	c := &llamaContext{handle: handle}
	c.allocateBuffers(capacity)
	return c
}

func (c *llamaContext) allocateBuffers(capacity int) {
	c.tokens = make([]int32, capacity)
	c.positions = make([]int32, capacity)
	c.seqIDs = make([]int32, capacity)
	c.seqIDPtrs = make([]*int32, capacity)
	c.seqCounts = make([]int32, capacity)
	c.outputs = make([]int8, capacity)
	for i := range capacity {
		c.seqIDPtrs[i] = &c.seqIDs[i]
		c.seqCounts[i] = 1
		c.outputs[i] = 1
	}
	// Pin the reusable buffers for the lifetime of the context (unpinned in
	// Close) so inferBatch avoids per-call pinner heap allocations.
	c.pinner.Pin(&c.tokens[0])
	c.pinner.Pin(&c.positions[0])
	c.pinner.Pin(&c.seqIDs[0])
	c.pinner.Pin(&c.seqIDPtrs[0])
	c.pinner.Pin(&c.seqCounts[0])
	c.pinner.Pin(&c.outputs[0])
}

func (c *llamaContext) prepareBatch(ids [][]int) llamaBatch {
	k := 0
	for s, seq := range ids {
		seqID := int32(s)
		for p, id := range seq {
			c.tokens[k] = int32(id)
			c.positions[k] = int32(p)
			c.seqIDs[k] = seqID
			k++
		}
	}
	return llamaBatch{
		tokenCount: int32(k),
		token:      &c.tokens[0],
		position:   &c.positions[0],
		seqCount:   &c.seqCounts[0],
		seqID:      &c.seqIDPtrs[0],
		outputs:    &c.outputs[0],
	}
}

// llamaInputTables are the input layer's lookup tables, which llama.cpp
// keeps on the CPU by default.
var llamaInputTables = append([]byte(`^(token_embd|token_types)\.weight$`), 0)

func openLlamaTextRuntime(ggufPath, library string, batchCap int) (textRuntime, error) {
	return openLlamaTextForBackend(ggufPath, library, llamaRegName, llamaBackend, "", batchCap)
}

func openLlamaCUDATextRuntime(ggufPath, library, cudaBackendLib string, batchCap int) (textRuntime, error) {
	if cudaBackendLib == "" {
		return nil, fmt.Errorf("%w: CUDA backend library is unavailable", errLlamaUnavailable)
	}
	return openLlamaTextForBackend(ggufPath, library, llamaCUDABackend, llamaCUDABackend, cudaBackendLib, batchCap)
}

func openLlamaCPUTextRuntime(ggufPath, library string, reason error) (textRuntime, error) {
	api, err := loadLlama(filepath.Dir(library))
	if err != nil {
		return nil, err
	}
	dev, err := api.selectCPU(reason)
	if err != nil {
		return nil, err
	}
	return newLlamaText(api, dev, ggufPath, 0)
}

func openLlamaTextForBackend(ggufPath, library, regName, backend, backendLib string, batchCap int) (*llamaText, error) {
	api, err := loadLlama(filepath.Dir(library))
	if err != nil {
		return nil, err
	}
	if backendLib != "" {
		if err := api.loadBackendLibrary(backendLib); err != nil {
			return nil, err
		}
	}
	dev, err := api.selectGPU(regName, backend)
	if err != nil {
		return nil, err
	}
	return newLlamaText(api, dev, ggufPath, batchCap)
}

func newLlamaText(api *llamaAPI, dev llamaDevice, modelPath string, batchCap int) (_ *llamaText, err error) {
	if !dev.isCPU && dev.name == "" {
		backend := dev.backend
		if backend == "" {
			backend = llamaBackend
		}
		return nil, fmt.Errorf("%w: ggml found no %s GPU", errLlamaUnavailable, backend)
	}
	if dev.backend == "" {
		if dev.isCPU {
			dev.backend = "CPU"
		} else {
			dev.backend = llamaBackend
		}
	}
	numContexts := llamaContexts
	if dev.isCPU {
		numContexts = 1
	}
	t := &llamaText{
		api:      api,
		device:   dev,
		batchCap: batchCap,
		bosToken: -1,
		eosToken: -1,
		sepToken: -1,
		idle:     make(chan *llamaContext, numContexts),
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, t.Close())
		}
	}()
	t.model, err = loadLlamaModel(api, dev, modelPath)
	if err != nil {
		return nil, err
	}
	hasEnc := api.hasEncoder != nil && api.hasEncoder(t.model)
	hasDec := api.hasDecoder != nil && api.hasDecoder(t.model)
	if hasEnc && hasDec {
		return nil, fmt.Errorf("%w: %s is an encoder-decoder model", errNotEmbeddingModel, filepath.Base(modelPath))
	}
	if !hasEnc && !hasDec {
		return nil, fmt.Errorf("%w: %s has neither encoder nor decoder", errNotEmbeddingModel, filepath.Base(modelPath))
	}
	t.useEncode = hasEnc && !hasDec

	if api.modelVocab != nil {
		t.vocab = api.modelVocab(t.model)
		if t.vocab == 0 {
			return nil, fmt.Errorf("llama.cpp could not load vocab for %s", filepath.Base(modelPath))
		}
		if api.vocabBOS != nil {
			t.bosToken = api.vocabBOS(t.vocab)
		}
		if api.vocabEOS != nil {
			t.eosToken = api.vocabEOS(t.vocab)
		}
		if api.vocabSEP != nil {
			t.sepToken = api.vocabSEP(t.vocab)
		}
	}

	if api.ctxTrain == nil {
		return nil, errors.New("llama.cpp llama_model_n_ctx_train is unavailable")
	}
	nCtxTrain := int(api.ctxTrain(t.model))
	if nCtxTrain <= 0 {
		return nil, fmt.Errorf("llama.cpp reported invalid context length %d", nCtxTrain)
	}
	t.maxTokens = nCtxTrain

	t.dims = int(api.outputWidth(t.model))
	if t.dims <= 0 {
		return nil, fmt.Errorf("llama.cpp reported invalid embedding size %d", t.dims)
	}
	// Match the actual GGUF, including local files and Ollama blobs. A
	// filename, repository alias or width alone does not identify a recipe.
	var name [128]byte
	if n := api.modelMeta(t.model, "general.name", &name[0], uintptr(len(name))); n > 0 && int(n) < len(name) {
		t.shortening = modelShortening(string(name[:n]), t.dims)
	}
	if err := t.initContexts(modelPath, numContexts); err != nil {
		return nil, err
	}
	return t, nil
}

func loadLlamaModel(api *llamaAPI, dev llamaDevice, modelPath string) (uintptr, error) {
	params := api.modelDefaults()
	if dev.isCPU {
		params.setInt32(modelNGPULayers, 0)
	} else {
		// -1 offloads every model layer to the GPU.
		params.setInt32(modelNGPULayers, -1)
	}
	var pinner runtime.Pinner
	defer pinner.Unpin()
	if dev.handle != 0 {
		// Pin the NULL-terminated device list so CUDA, Vulkan, and CPU backends
		// do not interfere when multiple are registered in the same process.
		devices := []uintptr{dev.handle, 0}
		pinner.Pin(&devices[0])
		params.setPointer(modelDevices, unsafe.Pointer(&devices[0]))
	}
	if !dev.isCPU && dev.buffer != 0 {
		// Keep the input layer's tables on the GPU too, so the first layer does
		// not run on the CPU and copy its output to the GPU on every call.
		overrides := []llamaTensorOverride{{pattern: &llamaInputTables[0], buffer: dev.buffer}, {}}
		// llama.cpp reads the overrides only while it loads the model.
		pinner.Pin(&llamaInputTables[0])
		pinner.Pin(&overrides[0])
		params.setPointer(modelTensorOverrides, unsafe.Pointer(&overrides[0]))
	}
	handle := api.loadModel(modelPath, params)
	if handle == 0 {
		return 0, api.errorWithLog("llama.cpp could not load %s", filepath.Base(modelPath))
	}
	return handle, nil
}

func (t *llamaText) initContexts(modelPath string, numContexts int) error {
	params := t.api.contextDefaults()
	initial := min(t.maxTokens, llamaInitialTokens)
	params.setUint32(contextNCtx, uint32(initial))
	params.setUint32(contextNBatch, uint32(initial))
	params.setUint32(contextNUBatch, uint32(initial))
	// llama.cpp reserves at least one output per sequence, bounded by n_batch.
	params.setUint32(contextNSeqMax, uint32(min(initial, maxBatchInputs)))
	// Let the GGUF metadata choose the model's pooling type (MEAN, CLS, LAST).
	params.setInt32(contextPoolingType, llamaPoolingUnspecified)
	params.setBool(contextEmbeddings, true)
	// Unified KV cache matches examples/embedding/embedding.cpp so n_ctx is
	// shared across sequences instead of being divided by n_seq_max.
	params.setBool(contextKVUnified, true)
	if t.device.isCPU {
		params.setBool(contextOffloadKQV, false)
	}
	threads, err := cpuThreadLimit()
	if err != nil {
		return err
	}
	if threads > 0 {
		params.setInt32(contextNThreads, int32(threads))
		params.setInt32(contextNThreadsBatch, int32(threads))
	}
	t.params = params
	for i := range numContexts {
		handle := t.api.initContext(t.model, params)
		if handle == 0 {
			return t.api.errorWithLog("llama.cpp could not create a context")
		}
		if i == 0 && t.api.poolingType != nil {
			t.pooling = t.api.poolingType(handle)
			if t.pooling == llamaPoolingNone || t.pooling == llamaPoolingRank || t.pooling == llamaPoolingUnspecified {
				t.api.freeContext(handle)
				return fmt.Errorf("%w: %s has pooling type %s", errNotEmbeddingModel, filepath.Base(modelPath), llamaPoolingName(t.pooling))
			}
		}
		c := newLlamaContext(handle, initial)
		t.contexts = append(t.contexts, c)
		t.idle <- c
	}
	return nil
}

// growContext runs while the caller exclusively owns c. Keep the previous
// context usable if llama.cpp cannot allocate the larger one.
func (t *llamaText) growContext(c *llamaContext, tokens int) error {
	// Round up in small steps. Attention scratch can grow quadratically.
	capacity := min(t.maxTokens, (tokens+llamaInitialTokens-1)/llamaInitialTokens*llamaInitialTokens)
	params := t.params
	params.setUint32(contextNCtx, uint32(capacity))
	params.setUint32(contextNBatch, uint32(capacity))
	// Only causal LAST pooling can reuse the KV cache across micro-batches.
	// Encoders and bidirectional attention need the entire sequence at once.
	// For MEAN and CLS llama.cpp would return only the final micro-batch's pool.
	if t.useEncode || t.pooling != llamaPoolingLast || !t.api.getCausalAttn(c.handle) {
		params.setUint32(contextNUBatch, uint32(capacity))
	}
	handle := t.api.initContext(t.model, params)
	if handle == 0 {
		return t.api.errorWithLog("llama.cpp could not grow context for %d tokens", tokens)
	}
	t.api.freeContext(c.handle)
	c.pinner.Unpin()
	c.handle = handle
	c.allocateBuffers(capacity)
	return nil
}

func (t *llamaText) isCPU() bool {
	return t.device.isCPU
}

func (t *llamaText) meanPooled() bool { return t.pooling == llamaPoolingMean }

func (t *llamaText) dimensions() int {
	return t.dims
}

func (t *llamaText) shorteningRecipe() shorteningRecipe { return t.shortening }

func (t *llamaText) placement() string {
	if t.device.isCPU {
		if t.device.reason == nil {
			return "CPU (llama.cpp)"
		}
		// Joined errors and native logs can span lines; keep the notice to one.
		reason := strings.Join(strings.Fields(t.device.reason.Error()), " ")
		return "CPU (llama.cpp) because no GPU could run it: " + reason
	}
	return "GPU " + t.device.name + " (llama.cpp " + t.device.backend + ")"
}

func (t *llamaText) batchTokens() int {
	if t.device.isCPU {
		return 0
	}
	budget := t.batchCap
	if budget <= 0 {
		if t.device.backend == llamaCUDABackend {
			budget = llamaCUDABatchTokens
		} else {
			budget = llamaBatchTokens
		}
	}
	return min(budget, t.maxTokens)
}

// tokenize encodes text with the GGUF's own vocabulary and special-token
// settings (matching common_tokenize(vocab, text, true, true) in
// examples/embedding/embedding.cpp), truncating to the model's context length
// while preserving any trailing SEP/EOS token.
func (t *llamaText) tokenize(text string) ([]int, error) {
	if t.api.tokenize == nil || t.vocab == 0 {
		return nil, errors.New("llama.cpp tokenizer is unavailable")
	}
	if len(text) > math.MaxInt32 {
		return nil, errors.New("input text exceeds maximum length")
	}
	var textPtr *byte
	var raw []byte
	if len(text) > 0 {
		raw = []byte(text)
		textPtr = &raw[0]
	} else {
		var zero byte
		textPtr = &zero
	}
	buf := make([]int32, max(len(text)+8, 16))
	var pin runtime.Pinner
	defer pin.Unpin()
	pin.Pin(textPtr)
	pin.Pin(&buf[0])
	n := t.api.tokenize(t.vocab, textPtr, int32(len(text)), &buf[0], int32(len(buf)), true, true)
	if n == math.MinInt32 {
		return nil, errors.New("llama.cpp tokenization overflow")
	}
	if n < 0 {
		needed := int(-n)
		buf = make([]int32, needed)
		pin.Pin(&buf[0])
		n = t.api.tokenize(t.vocab, textPtr, int32(len(text)), &buf[0], int32(len(buf)), true, true)
		if n < 0 {
			return nil, fmt.Errorf("llama.cpp tokenization failed with status %d", n)
		}
	}
	tokens := buf[:n]
	if len(tokens) > t.maxTokens {
		last := tokens[len(tokens)-1]
		tokens = tokens[:t.maxTokens]
		if t.maxTokens > 1 && ((t.sepToken >= 0 && last == t.sepToken) || (t.eosToken >= 0 && last == t.eosToken)) {
			tokens[t.maxTokens-1] = last
		}
	}
	if len(tokens) == 0 {
		switch {
		case t.eosToken >= 0:
			tokens = []int32{t.eosToken}
		case t.bosToken >= 0:
			tokens = []int32{t.bosToken}
		default:
			return nil, errors.New("llama.cpp produced zero tokens for input")
		}
	}
	out := make([]int, len(tokens))
	for i, tok := range tokens {
		out[i] = int(tok)
	}
	return out, nil
}

func (t *llamaText) infer(ctx context.Context, ids []int) ([]float32, error) {
	out, err := t.inferBatch(ctx, [][]int{ids})
	if err != nil {
		return nil, err
	}
	return out[0], nil
}

// inferBatch runs each input as its own sequence in one llama.cpp call,
// clearing context memory before each batch and selecting encode or decode
// from the model architecture (matching examples/embedding/embedding.cpp).
func (t *llamaText) inferBatch(ctx context.Context, ids [][]int) ([][]float32, error) {
	if len(ids) == 0 || len(ids) > maxBatchInputs {
		return nil, fmt.Errorf("llama.cpp accepts 1 to %d inputs per call, got %d", maxBatchInputs, len(ids))
	}
	total := 0
	for _, seq := range ids {
		if len(seq) == 0 {
			return nil, errors.New("llama.cpp cannot embed an empty input")
		}
		total += len(seq)
	}
	if total > t.maxTokens {
		return nil, fmt.Errorf("llama.cpp accepts at most %d tokens per call, got %d", t.maxTokens, total)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var c *llamaContext
	select {
	case c = <-t.idle:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { t.idle <- c }()
	if total > len(c.tokens) {
		if err := t.growContext(c, total); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if t.api.getMemory != nil && t.api.memoryClear != nil {
		if mem := t.api.getMemory(c.handle); mem != 0 {
			t.api.memoryClear(mem, true)
		}
	}
	batch := c.prepareBatch(ids)
	var status int32
	if t.useEncode {
		status = t.api.encode(c.handle, batch)
	} else {
		status = t.api.decode(c.handle, batch)
	}
	if status != 0 {
		return nil, t.api.errorWithLog("llama.cpp inference failed with status %d", status)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([][]float32, len(ids))
	for s := range ids {
		pooled := t.api.sequenceEmbed(c.handle, int32(s))
		if pooled == nil {
			return nil, fmt.Errorf("llama.cpp returned no embedding for input %d", s)
		}
		out[s] = slices.Clone(unsafe.Slice((*float32)(pooled), t.dims))
	}
	return out, nil
}

// Close frees the contexts and model; callers stop inference first.
func (t *llamaText) Close() error {
	for _, c := range t.contexts {
		t.api.freeContext(c.handle)
		c.pinner.Unpin()
	}
	if t.model != 0 {
		t.api.freeModel(t.model)
	}
	t.contexts, t.model = nil, 0
	return nil
}
