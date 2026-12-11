package embedserver

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/shirou/gopsutil/v4/cpu"
)

// llamaLibrary is llama.cpp, staged beside ONNX Runtime with ggml and its
// backends. ggml loads its Vulkan backend through the system Vulkan loader, so
// one build drives AMD, NVIDIA, and Intel GPUs.
const llamaLibrary = "libllama.so.1"

// Layouts and constants from include/llama.h and ggml/include/ggml-backend.h
// of the pinned llama.cpp release, identical on linux/amd64 and linux/arm64.
const (
	llamaModelParamsSize   = 80
	llamaContextParamsSize = 176

	modelNGPULayers = 16

	contextNCtx          = 0
	contextNBatch        = 4
	contextNUBatch       = 8
	contextNSeqMax       = 12
	contextNThreads      = 28
	contextNThreadsBatch = 32
	contextPoolingType   = 44
	contextEmbeddings    = 144

	llamaPoolingMean   = 1
	llamaProcessDecode = 1

	ggmlDeviceGPU  = 1
	ggmlDeviceIGPU = 2

	ggmlLogWarn  = 3
	ggmlLogError = 4
)

type llamaModelParams struct {
	raw [llamaModelParamsSize / 8]uint64
}
type llamaContextParams struct {
	raw [llamaContextParamsSize / 8]uint64
}

func (p *llamaModelParams) setInt32(offset uintptr, v int32) {
	*(*int32)(unsafe.Add(unsafe.Pointer(&p.raw), offset)) = v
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

	modelDefaults   func() llamaModelParams
	contextDefaults func() llamaContextParams
	loadModel       func(string, llamaModelParams) uintptr
	initContext     func(uintptr, llamaContextParams) uintptr
	embeddingSize   func(uintptr) int32
	freeContext     func(uintptr)
	freeModel       func(uintptr)
	memory          func(uintptr) uintptr
	clearMemory     func(uintptr, bool)
	batchInit       func(uintptr) uintptr
	batchFree       func(uintptr)
	batchClear      func(uintptr)
	batchAddToken   func(uintptr, int32, int32) int32
	batchSetPos     func(uintptr, int32, *int32) bool
	batchSetOutput  func(uintptr, int32, bool) bool
	process         func(uintptr, int32, uintptr) int32
	sequenceEmbed   func(uintptr, int32) unsafe.Pointer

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
	library, err := purego.Dlopen(filepath.Join(dir, llamaLibrary), purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, fmt.Errorf("load llama.cpp: %w", err)
	}
	l := &llamaAPI{dir: dir}
	var (
		backendInit    func()
		setLog         func(uintptr, uintptr)
		loadBackends   func(string)
		deviceCount    func() uintptr
		device         func(uintptr) uintptr
		deviceType     func(uintptr) int32
		deviceDescribe func(uintptr) string
		missing        error
	)
	// dlsym on the llama.cpp handle also searches libggml and libggml-base,
	// which it links.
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
		{&l.modelDefaults, "llama_model_default_params"},
		{&l.contextDefaults, "llama_context_default_params"},
		{&l.loadModel, "llama_model_load_from_file"},
		{&l.initContext, "llama_init_from_model"},
		{&l.embeddingSize, "llama_model_n_embd"},
		{&l.freeContext, "llama_free"},
		{&l.freeModel, "llama_model_free"},
		{&l.memory, "llama_get_memory"},
		{&l.clearMemory, "llama_memory_clear"},
		{&l.batchInit, "llama_batch_ext_init"},
		{&l.batchFree, "llama_batch_ext_free"},
		{&l.batchClear, "llama_batch_ext_clear"},
		{&l.batchAddToken, "llama_batch_ext_add_token"},
		{&l.batchSetPos, "llama_batch_ext_set_pos"},
		{&l.batchSetOutput, "llama_batch_ext_set_output_embd"},
		{&l.process, "llama_process"},
		{&l.sequenceEmbed, "llama_get_embeddings_seq"},
	} {
		address, err := purego.Dlsym(library, symbol.name)
		if err != nil {
			missing = errors.Join(missing, err)
			continue
		}
		purego.RegisterFunc(symbol.fn, address)
	}
	if missing != nil {
		return nil, fmt.Errorf("load llama.cpp: %w", missing)
	}
	// llama.cpp logs model metadata to stderr by default. Keep only warnings
	// and errors, to explain a failed load.
	setLog(purego.NewCallback(l.log), 0)
	backendInit()
	loadBackends(dir)
	var integrated string
	for i := range deviceCount() {
		d := device(i)
		switch deviceType(d) {
		case ggmlDeviceGPU:
			if l.gpu == "" {
				l.gpu = deviceDescribe(d)
			}
		case ggmlDeviceIGPU:
			if integrated == "" {
				integrated = deviceDescribe(d)
			}
		}
	}
	// llama.cpp offloads to discrete GPUs, and to an integrated GPU only when
	// there is no discrete one.
	if l.gpu == "" {
		l.gpu = integrated
	}
	return l, nil
}

func (l *llamaAPI) log(level uintptr, text *byte, _ uintptr) uintptr {
	if level != ggmlLogWarn && level != ggmlLogError || text == nil {
		return 0
	}
	line := strings.TrimSpace(cString(text))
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

// cString copies a NUL-terminated C string.
func cString(p *byte) string {
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}

// llamaText runs the text model with llama.cpp on a GPU.
type llamaText struct {
	api                   *llamaAPI
	model, context, batch uintptr
	dimensions            int
}

// maxTokens matches the tokenizer's truncation, so one batch holds any input.
const maxTokens = 2048

func openLlamaText(dir, model string) (_ *llamaText, err error) {
	api, err := loadLlama(dir)
	if err != nil {
		return nil, err
	}
	if api.gpu == "" {
		return nil, fmt.Errorf("%w: ggml found no Vulkan GPU", errLlamaUnavailable)
	}
	t := &llamaText{api: api}
	defer func() {
		if err != nil {
			err = errors.Join(err, t.Close())
		}
	}()
	modelParams := api.modelDefaults()
	modelParams.setInt32(modelNGPULayers, -1)
	if t.model = api.loadModel(model, modelParams); t.model == 0 {
		return nil, fmt.Errorf("llama.cpp could not load %s: %s", filepath.Base(model), api.lastLog())
	}
	contextParams := api.contextDefaults()
	contextParams.setInt32(contextNCtx, maxTokens)
	contextParams.setInt32(contextNBatch, maxTokens)
	contextParams.setInt32(contextNUBatch, maxTokens)
	contextParams.setInt32(contextNSeqMax, 1)
	contextParams.setInt32(contextPoolingType, llamaPoolingMean)
	contextParams.setBool(contextEmbeddings, true)
	// The GPU does the work; the CPU only schedules it, so respect CPU limits
	// as ONNX Runtime does.
	threads, err := textThreads()
	if err != nil {
		return nil, err
	}
	if threads > 0 {
		contextParams.setInt32(contextNThreads, int32(threads))
		contextParams.setInt32(contextNThreadsBatch, int32(threads))
	}
	if t.context = api.initContext(t.model, contextParams); t.context == 0 {
		return nil, fmt.Errorf("llama.cpp could not create a context: %s", api.lastLog())
	}
	if t.batch = api.batchInit(t.context); t.batch == 0 {
		return nil, errors.New("llama.cpp could not allocate a batch")
	}
	t.dimensions = int(api.embeddingSize(t.model))
	return t, nil
}

// textThreads bounds llama.cpp's CPU threads like ONNX Runtime's intra-op
// threads, or returns 0 to keep its default.
func textThreads() (int, error) {
	quota, err := cgroupCPULimit()
	if err != nil {
		return 0, fmt.Errorf("read CPU quota: %w", err)
	}
	physical, err := cpu.Counts(false)
	if err != nil || physical <= 0 {
		physical = runtime.NumCPU()
	}
	return intraOpThreads(runtime.GOMAXPROCS(0), quota, physical), nil
}

func (t *llamaText) placement() string {
	return "GPU " + t.api.gpu + " (llama.cpp Vulkan)"
}

func (t *llamaText) infer(ctx context.Context, ids []int) ([]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 || len(ids) > maxTokens {
		return nil, fmt.Errorf("llama.cpp accepts 1 to %d tokens, got %d", maxTokens, len(ids))
	}
	api := t.api
	// Each input is its own sequence; clear the previous one's state.
	api.clearMemory(api.memory(t.context), true)
	api.batchClear(t.batch)
	for i, id := range ids {
		index := api.batchAddToken(t.batch, 0, int32(id))
		if index < 0 {
			return nil, fmt.Errorf("llama.cpp batch rejected token %d: %d", i, index)
		}
		position := int32(i)
		if !api.batchSetPos(t.batch, index, &position) || !api.batchSetOutput(t.batch, index, true) {
			return nil, fmt.Errorf("llama.cpp batch rejected token %d", i)
		}
	}
	if status := api.process(t.context, llamaProcessDecode, t.batch); status != 0 {
		return nil, fmt.Errorf("llama.cpp inference failed with status %d: %s", status, api.lastLog())
	}
	pooled := api.sequenceEmbed(t.context, 0)
	if pooled == nil {
		return nil, errors.New("llama.cpp returned no embedding")
	}
	return append([]float32(nil), unsafe.Slice((*float32)(pooled), t.dimensions)...), ctx.Err()
}

func (t *llamaText) Close() error {
	if t.batch != 0 {
		t.api.batchFree(t.batch)
	}
	if t.context != 0 {
		t.api.freeContext(t.context)
	}
	if t.model != 0 {
		t.api.freeModel(t.model)
	}
	t.batch, t.context, t.model = 0, 0, 0
	return nil
}
