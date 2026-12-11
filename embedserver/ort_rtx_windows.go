package embedserver

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/windows"
)

const tensorRTRTXProvider = "NvTensorRTRTXExecutionProvider"

type rtxRegistration struct {
	references   int
	dependencies []uintptr
	environment  uintptr
}

// ORT's C CreateEnv shares an environment between model sessions. TensorRT/CUDA
// retain process-global callbacks: unloading and re-registering the plugin can
// call unmapped code. Keep one environment reference and its DLLs for the
// process lifetime; model sessions and their weights still close normally.
var rtxRegistrations = struct {
	sync.Mutex
	environments map[uintptr]*rtxRegistration
}{environments: make(map[uintptr]*rtxRegistration)}

func (o *ort) acquireTensorRTRTX(dir string, register func() error) (err error) {
	rtxRegistrations.Lock()
	defer rtxRegistrations.Unlock()
	if existing := rtxRegistrations.environments[o.env]; existing != nil {
		existing.references++
		return nil
	}
	var retainedEnv uintptr
	if err := o.check(o.createEnv(3, "kit-embed", &retainedEnv)); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			o.releaseEnv(retainedEnv)
		}
	}()
	driver, err := windows.LoadLibraryEx("nvcuda.dll", 0, windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	if err != nil {
		return fmt.Errorf("NVIDIA driver: %w", err)
	}
	// Never unload a driver probe before the CUDA runtime initializes.
	dependencies := []uintptr{uintptr(driver)}
	defer func() {
		if err != nil {
			for _, handle := range slices.Backward(dependencies) {
				err = errors.Join(err, closeLibrary(handle))
			}
		}
	}()
	// Absolute app-local paths also resolve dynamically loaded TensorRT plugins.
	// Do not mutate PATH or the process-wide DLL search policy.
	for _, name := range []string{"cudart64_13.dll", "tensorrt_rtx_1_8.dll", "tensorrt_onnxparser_rtx_1_8.dll", "tensorrt_plugins.dll"} {
		handle, err := openLibrary(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("load %s: %w", name, err)
		}
		dependencies = append(dependencies, handle)
	}
	// Native callbacks also refer to the core API table after a Local closes.
	var core windows.Handle
	if err := windows.GetModuleHandleEx(windows.GET_MODULE_HANDLE_EX_FLAG_PIN|windows.GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS, (*uint16)(o.platform.table), &core); err != nil {
		return err
	}
	if err := register(); err != nil {
		return err
	}
	rtxRegistrations.environments[o.env] = &rtxRegistration{1, dependencies, retainedEnv}
	return nil
}

func (o *ort) releaseTensorRTRTX() error {
	rtxRegistrations.Lock()
	defer rtxRegistrations.Unlock()
	registration := rtxRegistrations.environments[o.env]
	if registration == nil || registration.references == 0 {
		return errors.New("TensorRT RTX registration is not owned")
	}
	registration.references--
	return nil
}

// The standalone plugin includes its TensorRT and CUDA runtimes. It shares the
// shipped DirectML core, so unsupported hardware/models can still try DirectML.
func (o *ort) tryTensorRTRTX(table unsafe.Pointer, path unsafe.Pointer, options uintptr, dir string, text bool) (provider string, err error) {
	plugin := filepath.Join(dir, "onnxruntime_providers_nv_tensorrt_rtx.dll")
	if _, err := os.Stat(plugin); errors.Is(err, os.ErrNotExist) {
		return "", nil // Windows arm64 has only the cross-vendor DirectML runtime.
	} else if err != nil {
		return "", err
	}
	registered := false
	api := unsafe.Slice((*uintptr)(table), 317)
	var register func(uintptr, string, unsafe.Pointer) uintptr
	var getDevices func(uintptr, *unsafe.Pointer, *uintptr) uintptr
	var epName func(uintptr) string
	var hardware func(uintptr) uintptr
	var metadata func(uintptr) uintptr
	var getKey func(uintptr, string) string
	var clone func(uintptr, *uintptr) uintptr
	var addConfig func(uintptr, string, string) uintptr
	var appendProvider func(uintptr, uintptr, []uintptr, uintptr, []*byte, []*byte, uintptr) uintptr
	purego.RegisterFunc(&clone, api[12])
	purego.RegisterFunc(&addConfig, api[130])
	purego.RegisterFunc(&getKey, api[297])
	purego.RegisterFunc(&register, api[301])
	purego.RegisterFunc(&getDevices, api[303])
	purego.RegisterFunc(&appendProvider, api[304])
	purego.RegisterFunc(&metadata, api[311])
	purego.RegisterFunc(&epName, api[312])
	purego.RegisterFunc(&hardware, api[316])
	defer func() {
		if provider != "" {
			o.platform.rtx = true
			return
		}
		if registered {
			err = errors.Join(err, o.releaseTensorRTRTX())
		}
	}()
	pluginPath, err := modelPath(plugin)
	if err != nil {
		return "", err
	}
	var pin runtime.Pinner
	pin.Pin(pluginPath)
	defer pin.Unpin()
	o.platform.table = table
	if err := o.acquireTensorRTRTX(dir, func() error { return o.check(register(o.env, tensorRTRTXProvider, pluginPath)) }); err != nil {
		return "", err
	}
	registered = true
	var devices unsafe.Pointer
	var count uintptr
	if err := o.check(getDevices(o.env, &devices, &count)); err != nil {
		return "", err
	}
	type candidate struct {
		device uintptr
		rank   int
		name   string
	}
	var candidates []candidate
	for i, device := range unsafe.Slice((*uintptr)(devices), int(count)) {
		if epName(device) != tensorRTRTXProvider {
			continue
		}
		meta := metadata(hardware(device))
		rank, err := strconv.Atoi(getKey(meta, "DxgiHighPerformanceIndex"))
		if err != nil {
			rank = i
		}
		name := getKey(meta, "Description")
		if name == "" {
			name = "NVIDIA RTX GPU"
		}
		candidates = append(candidates, candidate{device, rank, name})
	}
	slices.SortStableFunc(candidates, func(a, b candidate) int { return a.rank - b.rank })
	if len(candidates) == 0 {
		return "", errors.New("no supported NVIDIA RTX devices")
	}
	var failures error
	for _, device := range candidates {
		try := func() error {
			var candidate uintptr
			if err := o.check(clone(options, &candidate)); err != nil {
				return err
			}
			defer o.releaseOptions(candidate)
			if err := o.check(o.setOptimization(candidate, 99)); err != nil {
				return err
			}
			if err := o.check(o.setIntraOp(candidate, 1)); err != nil {
				return err
			}
			if err := o.check(addConfig(candidate, "session.intra_op.allow_spinning", "0")); err != nil {
				return err
			}
			// CPU input/output tensor addresses change each call. Native graph
			// replay requires stable GPU bindings; never replay stale CPU inputs.
			key, value := []byte("enable_cuda_graph\x00"), []byte("0\x00")
			keys, values, devices := []*byte{&key[0]}, []*byte{&value[0]}, []uintptr{device.device}
			var pin runtime.Pinner
			defer pin.Unpin()
			pin.Pin(&key[0])
			pin.Pin(&value[0])
			pin.Pin(&keys[0])
			pin.Pin(&values[0])
			pin.Pin(&devices[0])
			if err := o.check(appendProvider(candidate, o.env, devices, 1, keys, values, 1)); err != nil {
				return err
			}
			return o.initializeGPU(table, path, candidate, tensorRTRTXProvider, text)
		}
		if err := try(); err == nil {
			return fmt.Sprintf("%s (%s)", tensorRTRTXProvider, device.name), nil
		} else {
			failures = errors.Join(failures, fmt.Errorf("%s: %w", device.name, err))
			if o.session != 0 {
				o.releaseSession(o.session)
				o.session = 0
			}
		}
	}
	return "", failures
}
