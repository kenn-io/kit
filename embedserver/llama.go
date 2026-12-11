//go:build linux || (darwin && arm64)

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

// Layouts and constants from include/llama.h and ggml/include/ggml-backend.h
// of the pinned llama.cpp release, identical on linux/amd64, linux/arm64, and
// darwin/arm64.
const (
	llamaModelParamsSize   = 80
	llamaContextParamsSize = 176

	modelTensorOverrides = 8
	modelNGPULayers      = 16

	contextNCtx          = 0
	contextNBatch        = 4
	contextNUBatch       = 8
	contextNSeqMax       = 12
	contextNThreads      = 28
	contextNThreadsBatch = 32
	contextPoolingType   = 44
	contextEmbeddings    = 144

	llamaPoolingMean = 1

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

func (p *llamaModelParams) setPointer(offset uintptr, v unsafe.Pointer) {
	*(*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(&p.raw), offset)) = v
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
	encode          func(uintptr, llamaBatch) int32
	sequenceEmbed   func(uintptr, int32) unsafe.Pointer
	deviceByType    func(int32) uintptr
	deviceBuffer    func(uintptr) uintptr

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
		{&l.encode, "llama_encode"},
		{&l.sequenceEmbed, "llama_get_embeddings_seq"},
		{&l.deviceByType, "ggml_backend_dev_by_type"},
		{&l.deviceBuffer, "ggml_backend_dev_buffer_type"},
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

// llamaContext is one llama_context with the arrays a batch passes to it.
type llamaContext struct {
	handle    uintptr
	tokens    []int32
	positions []int32
	seqCounts []int32
	seqIDs    []int32
	seqIDPtrs []*int32
}

// llamaBatch is struct llama_batch. The blank field keeps the C layout.
type llamaBatch struct {
	tokenCount int32
	token      *int32
	_          *float32 // embd
	position   *int32
	seqCount   *int32
	seqID      **int32
	// outputs flags each token as an output, as a mean needs.
	outputs *int8
}

// llamaTensorOverride is struct llama_model_tensor_buft_override.
type llamaTensorOverride struct {
	pattern *byte
	buffer  uintptr
}

// maxTokens matches the tokenizer's truncation, so one batch holds any input.
const maxTokens = 2048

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

func openLlamaText(dir, model string) (_ *llamaText, err error) {
	api, err := loadLlama(dir)
	if err != nil {
		return nil, err
	}
	if api.gpu == "" {
		return nil, fmt.Errorf("%w: ggml found no %s GPU", errLlamaUnavailable, llamaBackend)
	}
	t := &llamaText{api: api, idle: make(chan *llamaContext, llamaContexts)}
	defer func() {
		if err != nil {
			err = errors.Join(err, t.Close())
		}
	}()
	modelParams := api.modelDefaults()
	modelParams.setInt32(modelNGPULayers, -1)
	// Keep the input layer's tables on the GPU too, so the first layer does
	// not run on the CPU and copy its output to the GPU on every call.
	device := api.deviceByType(ggmlDeviceGPU)
	if device == 0 {
		device = api.deviceByType(ggmlDeviceIGPU)
	}
	overrides := []llamaTensorOverride{{&llamaInputTables[0], api.deviceBuffer(device)}, {}}
	// llama.cpp reads the overrides only while it loads the model.
	var pinner runtime.Pinner
	pinner.Pin(&llamaInputTables[0])
	pinner.Pin(&overrides[0])
	modelParams.setPointer(modelTensorOverrides, unsafe.Pointer(&overrides[0]))
	t.model = api.loadModel(model, modelParams)
	pinner.Unpin()
	if t.model == 0 {
		return nil, fmt.Errorf("llama.cpp could not load %s: %s", filepath.Base(model), api.lastLog())
	}
	contextParams := api.contextDefaults()
	contextParams.setInt32(contextNCtx, maxTokens)
	contextParams.setInt32(contextNBatch, maxTokens)
	contextParams.setInt32(contextNUBatch, maxTokens)
	contextParams.setInt32(contextNSeqMax, maxBatchInputs)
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
	for range llamaContexts {
		handle := api.initContext(t.model, contextParams)
		if handle == 0 {
			return nil, fmt.Errorf("llama.cpp could not create a context: %s", api.lastLog())
		}
		c := &llamaContext{
			handle:    handle,
			tokens:    make([]int32, maxTokens),
			positions: make([]int32, maxTokens),
			seqCounts: make([]int32, maxTokens),
			seqIDs:    make([]int32, maxTokens),
			seqIDPtrs: make([]*int32, maxTokens),
		}
		t.contexts = append(t.contexts, c)
		t.idle <- c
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
	var c *llamaContext
	select {
	case c = <-t.idle:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { t.idle <- c }()
	k := 0
	for s, seq := range ids {
		for p, id := range seq {
			c.tokens[k] = int32(id)
			c.positions[k] = int32(p)
			c.seqCounts[k] = 1
			c.seqIDs[k] = int32(s)
			c.seqIDPtrs[k] = &c.seqIDs[k]
			k++
		}
	}
	var pinner runtime.Pinner
	pinner.Pin(&c.tokens[0])
	pinner.Pin(&c.positions[0])
	pinner.Pin(&c.seqCounts[0])
	pinner.Pin(&c.seqIDs[0])
	pinner.Pin(&c.seqIDPtrs[0])
	pinner.Pin(&llamaOutputs[0])
	status := t.api.encode(c.handle, llamaBatch{
		tokenCount: int32(k),
		token:      &c.tokens[0],
		position:   &c.positions[0],
		seqCount:   &c.seqCounts[0],
		seqID:      &c.seqIDPtrs[0],
		outputs:    &llamaOutputs[0],
	})
	pinner.Unpin()
	if status != 0 {
		return nil, fmt.Errorf("llama.cpp inference failed with status %d: %s", status, t.api.lastLog())
	}
	out := make([][]float32, len(ids))
	for s := range ids {
		pooled := t.api.sequenceEmbed(c.handle, int32(s))
		if pooled == nil {
			return nil, fmt.Errorf("llama.cpp returned no embedding for input %d", s)
		}
		out[s] = append([]float32(nil), unsafe.Slice((*float32)(pooled), t.dimensions)...)
	}
	return out, ctx.Err()
}

// Close frees the contexts and model; callers stop inference first.
func (t *llamaText) Close() error {
	for _, c := range t.contexts {
		t.api.freeContext(c.handle)
	}
	if t.model != 0 {
		t.api.freeModel(t.model)
	}
	t.contexts, t.model = nil, 0
	return nil
}
