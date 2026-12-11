//go:build linux || (darwin && arm64) || (windows && amd64)

package embedserver

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"go.kenn.io/kit/internal/embedassets"
)

// LP64 ABI layouts and enum values from include/llama.h,
// ggml/include/ggml-backend.h, and ggml/include/ggml.h of the pinned llama.cpp
// release, shared by linux/amd64, linux/arm64, and darwin/arm64.
const (
	// struct llama_model_params
	llamaModelParamsSize = 80 // sizeof(struct llama_model_params)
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

	// enum llama_pooling_type
	llamaPoolingMean = 1 // LLAMA_POOLING_TYPE_MEAN

	// enum ggml_backend_dev_type
	ggmlDeviceGPU  = 1 // GGML_BACKEND_DEVICE_TYPE_GPU
	ggmlDeviceIGPU = 2 // GGML_BACKEND_DEVICE_TYPE_IGPU

	// enum ggml_log_level
	ggmlLogWarn  = 3 // GGML_LOG_LEVEL_WARN
	ggmlLogError = 4 // GGML_LOG_LEVEL_ERROR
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
	outputs    *int8    // int8_t *logits (1 marks a token for mean pooling)
}

// llamaTensorOverride matches struct llama_model_tensor_buft_override in include/llama.h.
type llamaTensorOverride struct {
	pattern *byte   // const char *pattern
	buffer  uintptr // ggml_backend_buffer_type_t buft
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

// llamaAPI holds llama.cpp, which stays loaded for the life of the process:
// ggml registers its backends globally, and GPU drivers may not unload.
type llamaAPI struct {
	dir string
	// gpu names the GPU llama.cpp offloads to, or is empty when ggml found none.
	gpu string
	// gpuBuffer is the selected GPU's ggml_backend_buffer_type_t, used to place
	// input lookup tables on the GPU when loading a model.
	gpuBuffer uintptr

	// C signatures from include/llama.h.
	modelDefaults   func() llamaModelParams                   // struct llama_model_params llama_model_default_params(void)
	contextDefaults func() llamaContextParams                 // struct llama_context_params llama_context_default_params(void)
	loadModel       func(string, llamaModelParams) uintptr    // struct llama_model *llama_model_load_from_file(const char *, struct llama_model_params)
	initContext     func(uintptr, llamaContextParams) uintptr // struct llama_context *llama_init_from_model(struct llama_model *, struct llama_context_params)
	embeddingSize   func(uintptr) int32                       // int32_t llama_model_n_embd(const struct llama_model *)
	freeContext     func(uintptr)                             // void llama_free(struct llama_context *)
	freeModel       func(uintptr)                             // void llama_model_free(struct llama_model *)
	encode          func(uintptr, llamaBatch) int32           // int32_t llama_encode(struct llama_context *, struct llama_batch)
	sequenceEmbed   func(uintptr, int32) unsafe.Pointer       // float *llama_get_embeddings_seq(struct llama_context *, llama_seq_id)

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
// missing or do not load, or ggml finds no GPU. Other failures are defects.
var errLlamaUnavailable = errors.New("llama.cpp unavailable")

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
	l := &llamaAPI{dir: dir}
	var (
		// Init-only C signatures from include/llama.h and ggml/include/ggml-backend.h.
		backendInit    func()                 // void llama_backend_init(void)
		setLog         func(uintptr, uintptr) // void llama_log_set(ggml_log_callback, void *)
		loadBackends   func(string)           // void ggml_backend_load_all_from_path(const char *)
		deviceCount    func() uintptr         // size_t ggml_backend_dev_count(void)
		device         func(uintptr) uintptr  // ggml_backend_dev_t ggml_backend_dev_get(size_t)
		deviceType     func(uintptr) int32    // enum ggml_backend_dev_type ggml_backend_dev_type(ggml_backend_dev_t)
		deviceDescribe func(uintptr) string   // const char *ggml_backend_dev_description(ggml_backend_dev_t)
		deviceBuffer   func(uintptr) uintptr  // ggml_backend_buffer_type_t ggml_backend_dev_buffer_type(ggml_backend_dev_t)
		missing        error
	)
	// dlsym on the llama.cpp handle also searches libggml and libggml-base on
	// Unix. On Windows, GetProcAddress only searches the target DLL, so load
	// ggml.dll for ggml_* symbols when needed.
	var ggmlLib uintptr
	for _, symbol := range []struct {
		fn   any
		name string
	}{
		{&backendInit, "llama_backend_init"},
		{&setLog, "llama_log_set"},
		{&loadBackends, "ggml_backend_load_all_from_path"},
		{&deviceCount, "ggml_backend_dev_count"},
		{&device, "ggml_backend_dev_get"},
		{&deviceType, "ggml_backend_dev_type"},
		{&deviceDescribe, "ggml_backend_dev_description"},
		{&deviceBuffer, "ggml_backend_dev_buffer_type"},
		{&l.modelDefaults, "llama_model_default_params"},
		{&l.contextDefaults, "llama_context_default_params"},
		{&l.loadModel, "llama_model_load_from_file"},
		{&l.initContext, "llama_init_from_model"},
		{&l.embeddingSize, "llama_model_n_embd"},
		{&l.freeContext, "llama_free"},
		{&l.freeModel, "llama_model_free"},
		{&l.encode, "llama_encode"},
		{&l.sequenceEmbed, "llama_get_embeddings_seq"},
	} {
		address, err := librarySymbol(library, symbol.name)
		if err != nil && runtime.GOOS == "windows" && strings.HasPrefix(symbol.name, "ggml_") {
			if ggmlLib == 0 {
				ggmlLib, _ = openLibrary(filepath.Join(dir, "ggml.dll"))
			}
			if ggmlLib != 0 {
				address, err = librarySymbol(ggmlLib, symbol.name)
			}
		}
		if err != nil {
			missing = errors.Join(missing, err)
			continue
		}
		purego.RegisterFunc(symbol.fn, address)
	}
	if missing != nil {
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
	if d := selectLlamaGPU(deviceCount(), device, deviceType); d != 0 {
		l.gpu = strings.TrimSpace(deviceDescribe(d))
		if l.gpu == "" {
			l.gpu = llamaBackend
		}
		l.gpuBuffer = deviceBuffer(d)
	}
	return l, nil
}

// selectLlamaGPU returns the first discrete GPU, or the first integrated GPU
// when no discrete one is present. CPU, software, and accelerator devices are
// ignored.
func selectLlamaGPU(count uintptr, get func(uintptr) uintptr, kind func(uintptr) int32) uintptr {
	var integrated uintptr
	for i := range count {
		d := get(i)
		if d == 0 {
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

// llamaText runs the text model with llama.cpp on a GPU.
type llamaText struct {
	api        *llamaAPI
	model      uintptr
	dimensions int
	// idle holds the contexts not running a batch. Two let the CPU prepare
	// one batch while the GPU runs the other.
	idle     chan *llamaContext
	contexts []*llamaContext
}

// llamaContexts matches batchWorkers, so every worker gets a context.
const llamaContexts = batchWorkers

// llamaContext is one llama_context with its pinned batch buffers.
type llamaContext struct {
	handle    uintptr
	pinner    runtime.Pinner
	tokens    []int32
	positions []int32
	seqIDs    []int32
	seqIDPtrs []*int32
}

func newLlamaContext(handle uintptr) *llamaContext {
	c := &llamaContext{
		handle:    handle,
		tokens:    make([]int32, maxTokens),
		positions: make([]int32, maxTokens),
		seqIDs:    make([]int32, maxTokens),
		seqIDPtrs: make([]*int32, maxTokens),
	}
	for i := range c.seqIDPtrs {
		c.seqIDPtrs[i] = &c.seqIDs[i]
	}
	// Pin the reusable buffers for the lifetime of the context (unpinned in
	// Close) so inferBatch avoids per-call pinner heap allocations.
	c.pinner.Pin(&c.tokens[0])
	c.pinner.Pin(&c.positions[0])
	c.pinner.Pin(&c.seqIDs[0])
	c.pinner.Pin(&c.seqIDPtrs[0])
	c.pinner.Pin(&llamaSeqCounts[0])
	c.pinner.Pin(&llamaOutputs[0])
	return c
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
		seqCount:   &llamaSeqCounts[0],
		seqID:      &c.seqIDPtrs[0],
		outputs:    &llamaOutputs[0],
	}
}

// maxTokens matches the tokenizer's truncation, so one batch holds any input.
const maxTokens = 2048

// llamaSeqCounts marks every token as belonging to one sequence.
var llamaSeqCounts = func() []int32 {
	counts := make([]int32, maxTokens)
	for i := range counts {
		counts[i] = 1
	}
	return counts
}()

// llamaOutputs flags every token of a batch as an output.
var llamaOutputs = func() []int8 {
	outputs := make([]int8, maxTokens)
	for i := range outputs {
		outputs[i] = 1
	}
	return outputs
}()

// llamaInputTables are the input layer's lookup tables, which llama.cpp
// keeps on the CPU by default.
var llamaInputTables = append([]byte(`^(token_embd|token_types)\.weight$`), 0)

func openGPUText(dir, library string) (*llamaText, error) {
	gguf, err := embedassets.InstalledAsset(dir, embedassets.TextModel, "model.gguf")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errLlamaUnavailable, err)
	}
	return openLlamaText(filepath.Dir(library), gguf)
}

func openLlamaTextRuntime(dir, library string) (textRuntime, error) {
	return openGPUText(dir, library)
}

func openLlamaText(dir, model string) (*llamaText, error) {
	api, err := loadLlama(dir)
	if err != nil {
		return nil, err
	}
	return newLlamaText(api, model)
}

func newLlamaText(api *llamaAPI, model string) (_ *llamaText, err error) {
	if api.gpu == "" {
		return nil, fmt.Errorf("%w: ggml found no %s GPU", errLlamaUnavailable, llamaBackend)
	}
	t := &llamaText{api: api, idle: make(chan *llamaContext, llamaContexts)}
	defer func() {
		if err != nil {
			err = errors.Join(err, t.Close())
		}
	}()
	t.model, err = loadLlamaModel(api, model)
	if err != nil {
		return nil, err
	}
	if err := t.initContexts(); err != nil {
		return nil, err
	}
	t.dimensions = int(api.embeddingSize(t.model))
	if t.dimensions <= 0 {
		return nil, fmt.Errorf("llama.cpp reported invalid embedding size %d", t.dimensions)
	}
	return t, nil
}

func loadLlamaModel(api *llamaAPI, model string) (uintptr, error) {
	params := api.modelDefaults()
	// -1 offloads every model layer to the GPU.
	params.setInt32(modelNGPULayers, -1)
	var pinner runtime.Pinner
	defer pinner.Unpin()
	if api.gpuBuffer != 0 {
		// Keep the input layer's tables on the GPU too, so the first layer does
		// not run on the CPU and copy its output to the GPU on every call.
		overrides := []llamaTensorOverride{{pattern: &llamaInputTables[0], buffer: api.gpuBuffer}, {}}
		// llama.cpp reads the overrides only while it loads the model.
		pinner.Pin(&llamaInputTables[0])
		pinner.Pin(&overrides[0])
		params.setPointer(modelTensorOverrides, unsafe.Pointer(&overrides[0]))
	}
	handle := api.loadModel(model, params)
	if handle == 0 {
		return 0, api.errorWithLog("llama.cpp could not load %s", filepath.Base(model))
	}
	return handle, nil
}

func (t *llamaText) initContexts() error {
	params := t.api.contextDefaults()
	params.setUint32(contextNCtx, maxTokens)
	params.setUint32(contextNBatch, maxTokens)
	params.setUint32(contextNUBatch, maxTokens)
	params.setUint32(contextNSeqMax, maxBatchInputs)
	params.setInt32(contextPoolingType, llamaPoolingMean)
	params.setBool(contextEmbeddings, true)
	// The GPU does the work; the CPU only schedules it, so respect CPU limits
	// as ONNX Runtime does.
	threads, err := cpuThreadLimit()
	if err != nil {
		return err
	}
	if threads > 0 {
		params.setInt32(contextNThreads, int32(threads))
		params.setInt32(contextNThreadsBatch, int32(threads))
	}
	for range llamaContexts {
		handle := t.api.initContext(t.model, params)
		if handle == 0 {
			return t.api.errorWithLog("llama.cpp could not create a context")
		}
		c := newLlamaContext(handle)
		t.contexts = append(t.contexts, c)
		t.idle <- c
	}
	return nil
}

func (t *llamaText) placement() string {
	return "GPU " + t.api.gpu + " (llama.cpp " + llamaBackend + ")"
}

func (t *llamaText) batchTokens() int { return llamaBatchTokens }

func (t *llamaText) infer(ctx context.Context, ids []int) ([]float32, error) {
	out, err := t.inferBatch(ctx, [][]int{ids})
	if err != nil {
		return nil, err
	}
	return out[0], nil
}

// inferBatch runs each input as its own sequence in one llama.cpp call. The
// non-causal mask keeps sequences from attending to each other, and
// nomic-bert keeps no memory between calls.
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
	if total > maxTokens {
		return nil, fmt.Errorf("llama.cpp accepts at most %d tokens per call, got %d", maxTokens, total)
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
	status := t.api.encode(c.handle, c.prepareBatch(ids))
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
		out[s] = slices.Clone(unsafe.Slice((*float32)(pooled), t.dimensions))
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
