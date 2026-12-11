package embedserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/windows"
)

type ortPlatform struct {
	table, path unsafe.Pointer
	options     uintptr
	runOptions  uintptr
	provider    string
	assignment  string
	rtx         bool
	text        []directMLTextSession // oldest first; inference is serialized
	reported    map[int]bool
	// native serializes session compilation and Run, but not CPU pooling.
	native  *sync.Mutex
	batches map[int]uintptr // five fixed (batch, length) engines, keyed by length
	query   uintptr         // B1/L128 avoids padding a lone short query to 32 rows
}

const ortAPIVersion = 24

type directMLTextSession struct {
	length  int
	session uintptr
}

func (o *ort) closePlatform() error {
	if o.platform.query != 0 {
		o.releaseSession(o.platform.query)
	}
	for _, session := range o.platform.batches {
		o.releaseSession(session)
	}
	for _, cached := range o.platform.text {
		o.releaseSession(cached.session)
	}
	if o.platform.options != 0 {
		o.releaseOptions(o.platform.options)
	}
	if o.platform.runOptions != 0 {
		api := unsafe.Slice((*uintptr)(o.platform.table), 98)
		var release func(uintptr)
		purego.RegisterFunc(&release, api[97])
		release(o.platform.runOptions)
	}
	var err error
	if o.platform.rtx {
		err = o.releaseTensorRTRTX()
	}
	return err
}

func (o *ort) textRunOptions() uintptr    { return o.platform.runOptions }
func (o *ort) platformAssignment() string { return o.platform.assignment }

func (o *ort) placement() string {
	if o.remote != nil {
		return "CUDAExecutionProvider (isolated worker)"
	}
	if o.platform.provider != "" {
		return o.platform.provider
	}
	return "CPUExecutionProvider"
}

// Dynamic sequence dimensions prevent DirectML graph fusion and leave rotary
// shape nodes on CPU. Specialize a padded length instead; attention masks hide
// padding, and infer pools only the original tokens. Two cached lengths cover
// a query and a chunk without unbounded copies of the model's GPU weights.
func (o *ort) textSession(ids []int) (uintptr, []int, error) {
	if o.platform.options == 0 { // CPU fallback
		return o.session, ids, nil
	}
	if o.platform.provider == "DmlExecutionProvider" {
		if err := o.disableDMLReplay(); err != nil {
			return 0, nil, err
		}
	}
	length := directMLTextLength(len(ids))
	input := make([]int, length)
	copy(input, ids)
	for i, cached := range o.platform.text {
		if cached.length == length {
			o.platform.text = append(slices.Delete(o.platform.text, i, i+1), cached)
			return cached.session, input, nil
		}
	}
	// Evict before compiling, bounding the peak number of resident sessions.
	if len(o.platform.text) == 2 {
		o.releaseSession(o.platform.text[0].session)
		o.platform.text = slices.Delete(o.platform.text, 0, 1)
	}
	api := unsafe.Slice((*uintptr)(o.platform.table), 166)
	var clone func(uintptr, *uintptr) uintptr
	var override func(uintptr, string, int64) uintptr
	var addConfig func(uintptr, string, string) uintptr
	purego.RegisterFunc(&clone, api[12])
	purego.RegisterFunc(&override, api[124])
	purego.RegisterFunc(&addConfig, api[130])
	var options uintptr
	if err := o.check(clone(o.platform.options, &options)); err != nil {
		return 0, nil, err
	}
	defer o.releaseOptions(options)
	if o.platform.provider == "DmlExecutionProvider" {
		if err := o.check(addConfig(options, "ep.dml.enable_graph_capture", "1")); err != nil {
			return 0, nil, err
		}
	}
	for name, value := range map[string]int64{"batch_size": 1, "sequence_length": int64(length)} {
		if err := o.check(override(options, name, value)); err != nil {
			return 0, nil, err
		}
	}
	var pin runtime.Pinner
	pin.Pin(o.platform.path)
	defer pin.Unpin()
	var session uintptr
	if err := o.check(o.createSession(o.env, o.platform.path, options, &session)); err != nil {
		if session != 0 {
			o.releaseSession(session)
		}
		return 0, nil, fmt.Errorf("specialize %s for %d tokens: %w", o.platform.provider, length, err)
	}
	gpu, cpu, err := o.assignmentCounts(o.platform.table, session)
	if err != nil {
		o.releaseSession(session)
		return 0, nil, err
	}
	if !o.platform.reported[length] {
		fmt.Fprintf(os.Stderr, "kennembed: text tokens=%d %s\n", length, assignmentDescription(gpu, cpu))
		o.platform.reported[length] = true
	}
	o.platform.text = append(o.platform.text, directMLTextSession{length, session})
	// Text now uses only specialized sessions. Faces retain their original
	// session because inferFloat never enters this path.
	if o.session != 0 {
		o.releaseSession(o.session)
		o.session = 0
	}
	return session, input, nil
}

func (o *ort) disableDMLReplay() error {
	if o.platform.runOptions != 0 {
		return nil
	}
	api := unsafe.Slice((*uintptr)(o.platform.table), 166)
	var createRunOptions func(*uintptr) uintptr
	var addRunConfig func(uintptr, string, string) uintptr
	purego.RegisterFunc(&createRunOptions, api[39])
	purego.RegisterFunc(&addRunConfig, api[165])
	var options uintptr
	if err := o.check(createRunOptions(&options)); err != nil {
		return err
	}
	// Enable whole-graph DML fusion, but never replay bindings to the CPU
	// tensors that change addresses and contents on each inference.
	if err := o.check(addRunConfig(options, "gpu_graph_id", "-1")); err != nil {
		var release func(uintptr)
		purego.RegisterFunc(&release, api[97])
		release(options)
		return err
	}
	o.platform.runOptions = options
	return nil
}

func directMLTextLength(length int) int {
	bucket := 32
	for bucket < length {
		bucket *= 2
	}
	return bucket
}

// Windows bundles DirectML and its CPU provider together. Probe real hardware
// adapters in Windows' performance order, never the software (WARP) adapter.
// Each attempt clones pristine options: a failed GPU session must not leave a
// provider factory or GPU-only settings in the CPU fallback.
func (o *ort) createPlatformSession(ctx context.Context, table unsafe.Pointer, path unsafe.Pointer, options uintptr, library, model string, text bool) error {
	o.platform.native = &sync.Mutex{}
	if o.cudaOnly {
		return o.createCUDASession(table, path, options, text)
	}
	adapters, gpuErr := directMLAdapters()
	if provider, err := o.tryTensorRTRTX(table, path, options, filepath.Dir(library), text); err == nil && provider != "" {
		fmt.Fprintln(os.Stderr, "kennembed: ONNX Runtime "+provider+"; "+o.platform.assignment)
		return nil
	} else if err != nil {
		gpuErr = errors.Join(gpuErr, fmt.Errorf("TensorRT RTX: %w", err))
	}
	if provider, err := o.tryCUDAPack(ctx, library, model, text); err == nil && provider != "" {
		fmt.Fprintln(os.Stderr, "kennembed: ONNX Runtime "+provider)
		return nil
	} else if err != nil {
		gpuErr = errors.Join(gpuErr, fmt.Errorf("CUDA: %w", err))
	}
	api := unsafe.Slice((*uintptr)(table), 217)
	var clone func(uintptr, *uintptr) uintptr
	var disableMemPattern func(uintptr) uintptr
	var setExecutionMode func(uintptr, int32) uintptr
	var addConfig func(uintptr, string, string) uintptr
	var appendProvider func(uintptr, string, []*byte, []*byte, uintptr) uintptr
	purego.RegisterFunc(&clone, api[12])
	purego.RegisterFunc(&setExecutionMode, api[13])
	purego.RegisterFunc(&disableMemPattern, api[17])
	purego.RegisterFunc(&addConfig, api[130])
	// SessionOptionsAppendExecutionProvider is slot 216 in the versioned C
	// header (including 1.24.4). Provider names in the DLL are not capability probes.
	purego.RegisterFunc(&appendProvider, api[216])
	provider, err := selectWindowsSession(adapters, gpuErr, func(adapter *directMLAdapter) error {
		if adapter == nil {
			return o.check(o.createSession(o.env, path, options, &o.session))
		}
		var candidate uintptr
		if err := o.check(clone(options, &candidate)); err != nil {
			return err
		}
		defer o.releaseOptions(candidate)
		// GPU kernels support the fused FP16 graph that the CPU provider in
		// older runtimes rejects. One CPU thread handles shape/control work.
		if err := o.check(o.setOptimization(candidate, 99)); err != nil {
			return err
		}
		if err := o.check(o.setIntraOp(candidate, 1)); err != nil {
			return err
		}
		// DirectML requires sequential execution and no memory patterns.
		if err := o.check(setExecutionMode(candidate, 0)); err != nil {
			return err
		}
		if err := o.check(disableMemPattern(candidate)); err != nil {
			return err
		}
		// CPU shape kernels must not spin worker threads while the GPU works.
		if err := o.check(addConfig(candidate, "session.intra_op.allow_spinning", "0")); err != nil {
			return err
		}
		key, value := []byte("device_id\x00"), append([]byte(strconv.Itoa(adapter.index)), 0)
		keys, values := []*byte{&key[0]}, []*byte{&value[0]}
		var pin runtime.Pinner
		defer pin.Unpin()
		for _, p := range []*byte{&key[0], &value[0]} {
			pin.Pin(p)
		}
		pin.Pin(&keys[0])
		pin.Pin(&values[0])
		if err := o.check(appendProvider(candidate, "DML", keys, values, 1)); err != nil {
			return err
		}
		err := o.initializeGPU(table, path, candidate, "DmlExecutionProvider", text)
		if err != nil && o.session != 0 {
			o.releaseSession(o.session)
			o.session = 0
		}
		return err
	})
	if err != nil {
		return err
	}
	if o.platform.assignment != "" {
		provider += "; " + o.platform.assignment
	}
	fmt.Fprintln(os.Stderr, "kennembed: ONNX Runtime "+provider)
	return nil
}

// Keep pristine GPU options for later lengths; only the initial text session
// fixes sequence_length. Face graphs already carry their image dimensions.
func (o *ort) initializeGPU(table unsafe.Pointer, path unsafe.Pointer, options uintptr, provider string, text bool) error {
	api := unsafe.Slice((*uintptr)(table), 131)
	var clone func(uintptr, *uintptr) uintptr
	var override func(uintptr, string, int64) uintptr
	var addConfig func(uintptr, string, string) uintptr
	purego.RegisterFunc(&clone, api[12])
	purego.RegisterFunc(&override, api[124])
	purego.RegisterFunc(&addConfig, api[130])
	if o.apiVersion >= 24 {
		if err := o.check(addConfig(options, "session.record_ep_graph_assignment_info", "1")); err != nil {
			return err
		}
	}
	var retained uintptr
	if err := o.check(clone(options, &retained)); err != nil {
		return err
	}
	if text {
		for name, value := range map[string]int64{"batch_size": 1, "sequence_length": 32} {
			if err := o.check(override(options, name, value)); err != nil {
				o.releaseOptions(retained)
				return err
			}
		}
		if provider == "DmlExecutionProvider" {
			if err := o.check(addConfig(options, "ep.dml.enable_graph_capture", "1")); err != nil {
				o.releaseOptions(retained)
				return err
			}
		}
	}
	if err := o.check(o.createSession(o.env, path, options, &o.session)); err != nil {
		o.releaseOptions(retained)
		return err
	}
	gpu, cpu, err := o.assignmentCounts(table, o.session)
	if err != nil {
		o.releaseOptions(retained)
		return err
	}
	if gpu == 0 {
		o.releaseOptions(retained)
		return fmt.Errorf("%s accepted no GPU nodes", provider)
	}
	o.platform.table, o.platform.path, o.platform.options, o.platform.provider = table, path, retained, provider
	o.platform.assignment = assignmentDescription(gpu, cpu)
	if text {
		o.platform.text = []directMLTextSession{{32, o.session}}
		o.platform.reported = map[int]bool{32: true}
		o.session = 0
	}
	return nil
}

// API 24 records assignment before extended provider fusion, so these counts
// describe model operators rather than just the final fused GPU partition.
func (o *ort) assignmentCounts(table unsafe.Pointer, session uintptr) (gpu, cpu int, err error) {
	if o.apiVersion < 24 || o.remote != nil {
		return -1, 0, nil
	}
	api := unsafe.Slice((*uintptr)(table), 410)
	var subgraphs func(uintptr, *unsafe.Pointer, *uintptr) uintptr
	var epName func(uintptr, **byte) uintptr
	var nodes func(uintptr, *unsafe.Pointer, *uintptr) uintptr
	purego.RegisterFunc(&subgraphs, api[407])
	purego.RegisterFunc(&epName, api[408])
	purego.RegisterFunc(&nodes, api[409])
	var graphs unsafe.Pointer
	var count uintptr
	if err := o.check(subgraphs(session, &graphs, &count)); err != nil {
		return 0, 0, err
	}
	for _, graph := range unsafe.Slice((*uintptr)(graphs), int(count)) {
		var name *byte
		var assigned unsafe.Pointer
		var nodeCount uintptr
		if err := o.check(epName(graph, &name)); err != nil {
			return 0, 0, err
		}
		if err := o.check(nodes(graph, &assigned, &nodeCount)); err != nil {
			return 0, 0, err
		}
		if windows.BytePtrToString(name) == "CPUExecutionProvider" {
			cpu += int(nodeCount)
		} else {
			gpu += int(nodeCount)
		}
	}
	return gpu, cpu, nil
}

func assignmentDescription(gpu, cpu int) string {
	if gpu < 0 {
		return "CPU EP fallback disabled (runtime API has no node-count report)"
	}
	return fmt.Sprintf("nodes GPU=%d CPU=%d", gpu, cpu)
}

func selectWindowsSession(adapters []directMLAdapter, gpuErr error, create func(*directMLAdapter) error) (string, error) {
	for i := range adapters {
		adapter := &adapters[i]
		if err := create(adapter); err == nil {
			return fmt.Sprintf("DmlExecutionProvider (%s)", adapter.name), nil
		} else {
			gpuErr = errors.Join(gpuErr, fmt.Errorf("%s: %w", adapter.name, err))
		}
	}
	if err := create(nil); err != nil {
		return "", errors.Join(err, gpuErr)
	}
	return "CPUExecutionProvider; GPU unavailable: " + strings.Join(strings.Fields(fmt.Sprint(gpuErr)), " "), nil
}

type directMLAdapter struct {
	index int
	name  string
}

// DXGI_ADAPTER_DESC1 uses SIZE_T for the memory fields on both architectures.
type dxgiAdapterDesc struct {
	description                         [128]uint16
	vendor, device, subsystem, revision uint32
	videoMemory, systemMemory, shared   uintptr
	luid                                windows.LUID
	flags                               uint32
}

type dxgiObject struct{ vtable *[30]uintptr }

//go:uintptrescapes
func comCall(object *dxgiObject, method int, args ...uintptr) uintptr {
	if object == nil || object.vtable == nil {
		return 0x80004003 // E_POINTER
	}
	result, _, _ := syscall.SyscallN(object.vtable[method], append([]uintptr{uintptr(unsafe.Pointer(object))}, args...)...)
	return result
}

func dxgiError(operation string, result uintptr) error {
	return fmt.Errorf("%s: HRESULT 0x%08x", operation, uint32(result))
}

func directMLAdapters() ([]directMLAdapter, error) {
	// IDXGIFactory6 and IDXGIAdapter1, from dxgi1_6.h and dxgi.h.
	factoryID := windows.GUID{Data1: 0xc1b6694f, Data2: 0xff09, Data3: 0x44a9, Data4: [8]byte{0xb0, 0x3c, 0x77, 0x90, 0x0a, 0x0a, 0x1d, 0x17}}
	adapterID := windows.GUID{Data1: 0x29038f61, Data2: 0x3839, Data3: 0x4626, Data4: [8]byte{0x91, 0xfd, 0x08, 0x68, 0x79, 0x01, 0x1a, 0x05}}
	var factory *dxgiObject
	create := windows.NewLazySystemDLL("dxgi.dll").NewProc("CreateDXGIFactory1")
	if err := create.Find(); err != nil {
		return nil, err
	}
	hr, _, _ := create.Call(uintptr(unsafe.Pointer(&factoryID)), uintptr(unsafe.Pointer(&factory)))
	if int32(hr) < 0 {
		return nil, dxgiError("create DXGI factory", hr)
	}
	defer comCall(factory, 2)
	// The provider's device_id uses EnumAdapters1 ordering. Map that to the
	// high-performance ordering by LUID so a display iGPU does not win by index.
	indices := make(map[windows.LUID]int)
	for i := 0; ; i++ {
		var adapter *dxgiObject
		hr := comCall(factory, 12, uintptr(i), uintptr(unsafe.Pointer(&adapter)))
		if uint32(hr) == 0x887a0002 { // DXGI_ERROR_NOT_FOUND
			break
		}
		if int32(hr) < 0 {
			return nil, dxgiError("enumerate DXGI adapters", hr)
		}
		var desc dxgiAdapterDesc
		hr = comCall(adapter, 10, uintptr(unsafe.Pointer(&desc)))
		comCall(adapter, 2)
		if int32(hr) < 0 {
			return nil, dxgiError("describe DXGI adapter", hr)
		}
		indices[desc.luid] = i
	}
	var adapters []directMLAdapter
	for i := 0; ; i++ {
		var adapter *dxgiObject
		hr := comCall(factory, 29, uintptr(i), 2, uintptr(unsafe.Pointer(&adapterID)), uintptr(unsafe.Pointer(&adapter))) // DXGI_GPU_PREFERENCE_HIGH_PERFORMANCE
		if uint32(hr) == 0x887a0002 {
			break
		}
		if int32(hr) < 0 {
			return nil, dxgiError("rank DXGI adapters", hr)
		}
		var desc dxgiAdapterDesc
		hr = comCall(adapter, 10, uintptr(unsafe.Pointer(&desc)))
		comCall(adapter, 2)
		if int32(hr) < 0 {
			return nil, dxgiError("describe ranked DXGI adapter", hr)
		}
		index, ok := indices[desc.luid]
		if ok && desc.flags&2 == 0 { // DXGI_ADAPTER_FLAG_SOFTWARE
			adapters = append(adapters, directMLAdapter{index: index, name: windows.UTF16ToString(desc.description[:])})
		}
	}
	if len(adapters) == 0 {
		return nil, errors.New("no hardware GPU adapters")
	}
	return adapters, nil
}
