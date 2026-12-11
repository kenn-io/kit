package embedserver

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// ortAPIVersion requires ONNX Runtime 1.24 or newer (tested with 1.32.0) for
// plugin EP registration and graph assignment inspection.
const ortAPIVersion uint32 = 24

const (
	tensorRTRTXProvider = "NvTensorRTRTXExecutionProvider"
	cudaProvider        = "CUDAExecutionProvider"
	cpuProvider         = "CPUExecutionProvider"
	// defaultCUDAMemLimit caps the CUDA arena so a 137M-parameter model does
	// not grow to multi-gigabyte VRAM allocations on shared GPUs.
	defaultCUDAMemLimit uint64 = 2 << 30
)

type ortPluginReg struct {
	dependencies []uintptr
}

type ortEPDevice struct {
	handle uintptr
	rank   int
	name   string
}

// ortRuntime owns one process-wide ONNX Runtime library handle, its shared
// OrtEnv, API 24+ function table, and idempotent execution-provider plugin
// registrations. Text and face sessions share one runtime.
type ortRuntime struct {
	path      string
	library   uintptr
	table     unsafe.Pointer
	env       uintptr
	allocator uintptr

	mu      sync.Mutex
	refs    int
	pinned  bool
	plugins map[string]*ortPluginReg

	// Core OrtApi slots (API 24+, verified against ONNX Runtime 1.32.0).
	errorMessage             func(uintptr) string                                                                    // 2
	createEnv                func(int32, string, *uintptr) uintptr                                                   // 3
	createSession            func(uintptr, unsafe.Pointer, uintptr, *uintptr) uintptr                                // 7
	run                      func(uintptr, uintptr, []*byte, []uintptr, uintptr, []*byte, uintptr, *uintptr) uintptr // 9
	createOptions            func(*uintptr) uintptr                                                                  // 10
	cloneOptions             func(uintptr, *uintptr) uintptr                                                         // 12
	enableProfiling          func(uintptr, unsafe.Pointer) uintptr                                                   // 14
	setOptimization          func(uintptr, int32) uintptr                                                            // 23
	setIntraOp               func(uintptr, int32) uintptr                                                            // 24
	createTensor             func(uintptr, []int64, uintptr, int32, *uintptr) uintptr                                // 48
	tensorData               func(uintptr, *unsafe.Pointer) uintptr                                                  // 51
	tensorShapeElementCount  func(uintptr, *uintptr) uintptr                                                         // 64
	tensorTypeAndShape       func(uintptr, *uintptr) uintptr                                                         // 65
	allocatorFree            func(uintptr, unsafe.Pointer) uintptr                                                   // 76
	getAllocator             func(*uintptr) uintptr                                                                  // 78
	releaseEnv               func(uintptr)                                                                           // 92
	releaseStatus            func(uintptr)                                                                           // 93
	releaseSession           func(uintptr)                                                                           // 95
	releaseValue             func(uintptr)                                                                           // 96
	releaseTensorShapeInfo   func(uintptr)                                                                           // 99
	releaseOptions           func(uintptr)                                                                           // 100
	endProfiling             func(uintptr, uintptr, **byte) uintptr                                                  // 110
	addFreeDimOverride       func(uintptr, string, int64) uintptr                                                    // 124
	addSessionConfig         func(uintptr, string, string) uintptr                                                   // 130
	appendCUDAv2             func(uintptr, uintptr) uintptr                                                          // 204
	createCUDAOptions        func(*uintptr) uintptr                                                                  // 205
	updateCUDAOptions        func(uintptr, []*byte, []*byte, uintptr) uintptr                                        // 206
	releaseCUDAOptions       func(uintptr)                                                                           // 208
	appendProvider           func(uintptr, string, []*byte, []*byte, uintptr) uintptr                                // 216
	getKeyValue              func(uintptr, string) string                                                            // 297
	registerEpLibrary        func(uintptr, string, unsafe.Pointer) uintptr                                           // 301
	getEpDevices             func(uintptr, *unsafe.Pointer, *uintptr) uintptr                                        // 303
	appendProviderV2         func(uintptr, uintptr, []uintptr, uintptr, []*byte, []*byte, uintptr) uintptr           // 304
	hardwareMetadata         func(uintptr) uintptr                                                                   // 311
	epDeviceEpName           func(uintptr) string                                                                    // 312
	epDeviceHardware         func(uintptr) uintptr                                                                   // 316
	sessionEpGraphAssignment func(uintptr, *unsafe.Pointer, *uintptr) uintptr                                        // 407
	epSubgraphEpName         func(uintptr, **byte) uintptr                                                           // 408
	epSubgraphNodes          func(uintptr, *unsafe.Pointer, *uintptr) uintptr                                        // 409
}

var (
	ortRuntimesMu sync.Mutex
	ortRuntimes   = map[string]*ortRuntime{}
)

// acquireORTRuntime returns a shared ortRuntime for library, incrementing its
// session reference count.
func acquireORTRuntime(library string) (*ortRuntime, error) {
	clean, err := filepath.Abs(library)
	if err != nil {
		return nil, err
	}
	ortRuntimesMu.Lock()
	defer ortRuntimesMu.Unlock()
	if rt, ok := ortRuntimes[clean]; ok {
		rt.mu.Lock()
		rt.refs++
		rt.mu.Unlock()
		return rt, nil
	}
	rt, err := openORTRuntime(clean)
	if err != nil {
		return nil, err
	}
	rt.refs = 1
	ortRuntimes[clean] = rt
	return rt, nil
}

func openORTRuntime(library string) (_ *ortRuntime, err error) {
	rt := &ortRuntime{path: library, plugins: make(map[string]*ortPluginReg)}
	rt.library, err = openLibrary(library)
	if err != nil {
		return nil, fmt.Errorf("load ONNX Runtime: %w", err)
	}
	defer func() {
		if err != nil {
			if rt.env != 0 {
				rt.releaseEnv(rt.env)
			}
			err = errors.Join(err, closeLibrary(rt.library))
		}
	}()
	symbol, err := librarySymbol(rt.library, "OrtGetApiBase")
	if err != nil {
		return nil, err
	}
	var base func() unsafe.Pointer
	purego.RegisterFunc(&base, symbol)
	b := (*uintptr)(base())
	var getAPI func(uint32) unsafe.Pointer
	purego.RegisterFunc(&getAPI, *b)
	table := getAPI(ortAPIVersion)
	if table == nil {
		return nil, fmt.Errorf("ONNX Runtime API %d unavailable", ortAPIVersion)
	}
	rt.table = table
	api := unsafe.Slice((*uintptr)(table), 410)
	purego.RegisterFunc(&rt.errorMessage, api[2])
	purego.RegisterFunc(&rt.createEnv, api[3])
	purego.RegisterFunc(&rt.createSession, api[7])
	purego.RegisterFunc(&rt.run, api[9])
	purego.RegisterFunc(&rt.createOptions, api[10])
	purego.RegisterFunc(&rt.cloneOptions, api[12])
	purego.RegisterFunc(&rt.enableProfiling, api[14])
	purego.RegisterFunc(&rt.setOptimization, api[23])
	purego.RegisterFunc(&rt.setIntraOp, api[24])
	purego.RegisterFunc(&rt.createTensor, api[48])
	purego.RegisterFunc(&rt.tensorData, api[51])
	purego.RegisterFunc(&rt.tensorShapeElementCount, api[64])
	purego.RegisterFunc(&rt.tensorTypeAndShape, api[65])
	purego.RegisterFunc(&rt.allocatorFree, api[76])
	purego.RegisterFunc(&rt.getAllocator, api[78])
	purego.RegisterFunc(&rt.releaseEnv, api[92])
	purego.RegisterFunc(&rt.releaseStatus, api[93])
	purego.RegisterFunc(&rt.releaseSession, api[95])
	purego.RegisterFunc(&rt.releaseValue, api[96])
	purego.RegisterFunc(&rt.releaseTensorShapeInfo, api[99])
	purego.RegisterFunc(&rt.releaseOptions, api[100])
	purego.RegisterFunc(&rt.endProfiling, api[110])
	purego.RegisterFunc(&rt.addFreeDimOverride, api[124])
	purego.RegisterFunc(&rt.addSessionConfig, api[130])
	purego.RegisterFunc(&rt.appendCUDAv2, api[204])
	purego.RegisterFunc(&rt.createCUDAOptions, api[205])
	purego.RegisterFunc(&rt.updateCUDAOptions, api[206])
	purego.RegisterFunc(&rt.releaseCUDAOptions, api[208])
	purego.RegisterFunc(&rt.appendProvider, api[216])
	purego.RegisterFunc(&rt.getKeyValue, api[297])
	purego.RegisterFunc(&rt.registerEpLibrary, api[301])
	purego.RegisterFunc(&rt.getEpDevices, api[303])
	purego.RegisterFunc(&rt.appendProviderV2, api[304])
	purego.RegisterFunc(&rt.hardwareMetadata, api[311])
	purego.RegisterFunc(&rt.epDeviceEpName, api[312])
	purego.RegisterFunc(&rt.epDeviceHardware, api[316])
	purego.RegisterFunc(&rt.sessionEpGraphAssignment, api[407])
	purego.RegisterFunc(&rt.epSubgraphEpName, api[408])
	purego.RegisterFunc(&rt.epSubgraphNodes, api[409])

	if err := rt.check(rt.createEnv(3, "kit-embed", &rt.env)); err != nil {
		return nil, err
	}
	if err := rt.check(rt.getAllocator(&rt.allocator)); err != nil {
		return nil, err
	}
	return rt, nil
}

func (rt *ortRuntime) check(status uintptr) error {
	if status == 0 {
		return nil
	}
	message := rt.errorMessage(status)
	rt.releaseStatus(status)
	return fmt.Errorf("ONNX Runtime: %s", message)
}

func (rt *ortRuntime) pin() error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.pinned {
		return nil
	}
	if err := pinLibrary(rt.table); err != nil {
		return err
	}
	rt.pinned = true
	return nil
}

func (rt *ortRuntime) release() error {
	ortRuntimesMu.Lock()
	defer ortRuntimesMu.Unlock()
	rt.mu.Lock()
	rt.refs--
	if rt.refs > 0 || rt.pinned {
		rt.mu.Unlock()
		return nil
	}
	rt.mu.Unlock()
	delete(ortRuntimes, rt.path)
	if rt.env != 0 {
		rt.releaseEnv(rt.env)
		rt.env = 0
	}
	return closeLibrary(rt.library)
}

// registerPlugin loads dependencies and registers an execution provider library
// once per shared OrtEnv. Once registered, the runtime stays pinned for the
// process lifetime because vendor plugins (TensorRT/CUDA) retain process-global
// callbacks that must not jump into unmapped code after unload.
func (rt *ortRuntime) registerPlugin(epName, pluginPath string, systemDeps, localDeps []string) (err error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if _, ok := rt.plugins[epName]; ok {
		return nil
	}
	var handles []uintptr
	defer func() {
		if err != nil {
			for _, h := range slices.Backward(handles) {
				err = errors.Join(err, closeLibrary(h))
			}
		}
	}()
	for _, sys := range systemDeps {
		h, loadErr := openSystemLibrary(sys)
		if loadErr != nil {
			return fmt.Errorf("load %s: %w", sys, loadErr)
		}
		handles = append(handles, h)
	}
	for _, dep := range localDeps {
		h, loadErr := openLibraryGlobal(dep)
		if loadErr != nil {
			return fmt.Errorf("load %s: %w", filepath.Base(dep), loadErr)
		}
		handles = append(handles, h)
	}
	if err := pinLibrary(rt.table); err != nil {
		return err
	}
	nativePath, hold, err := modelPath(pluginPath)
	if err != nil {
		return err
	}
	var pin runtime.Pinner
	pin.Pin(nativePath)
	defer pin.Unpin()
	err = rt.check(rt.registerEpLibrary(rt.env, epName, nativePath))
	runtime.KeepAlive(hold)
	if err != nil {
		return err
	}
	rt.pinned = true
	rt.plugins[epName] = &ortPluginReg{dependencies: handles}
	return nil
}

func (rt *ortRuntime) epDevices(epName string) ([]ortEPDevice, error) {
	var devices unsafe.Pointer
	var count uintptr
	if err := rt.check(rt.getEpDevices(rt.env, &devices, &count)); err != nil {
		return nil, err
	}
	var candidates []ortEPDevice
	for i, dev := range unsafe.Slice((*uintptr)(devices), int(count)) {
		if rt.epDeviceEpName(dev) != epName {
			continue
		}
		meta := rt.hardwareMetadata(rt.epDeviceHardware(dev))
		rank, err := strconv.Atoi(rt.getKeyValue(meta, "DxgiHighPerformanceIndex"))
		if err != nil {
			rank = i
		}
		name := rt.getKeyValue(meta, "Description")
		if name == "" {
			name = epName
		}
		candidates = append(candidates, ortEPDevice{handle: dev, rank: rank, name: name})
	}
	slices.SortStableFunc(candidates, func(a, b ortEPDevice) int { return a.rank - b.rank })
	return candidates, nil
}

// assignmentCounts reports how many model nodes ONNX Runtime assigned to a
// non-CPU execution provider versus CPUExecutionProvider.
func (rt *ortRuntime) assignmentCounts(session uintptr) (gpu, cpu int, err error) {
	var graphs unsafe.Pointer
	var count uintptr
	if err := rt.check(rt.sessionEpGraphAssignment(session, &graphs, &count)); err != nil {
		return 0, 0, err
	}
	for _, graph := range unsafe.Slice((*uintptr)(graphs), int(count)) {
		var name *byte
		var assigned unsafe.Pointer
		var nodeCount uintptr
		if err := rt.check(rt.epSubgraphEpName(graph, &name)); err != nil {
			return 0, 0, err
		}
		if err := rt.check(rt.epSubgraphNodes(graph, &assigned, &nodeCount)); err != nil {
			return 0, 0, err
		}
		if name != nil && cString(name) == cpuProvider {
			cpu += int(nodeCount)
		} else {
			gpu += int(nodeCount)
		}
	}
	return gpu, cpu, nil
}
