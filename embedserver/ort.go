package embedserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"unsafe"

	"github.com/shirou/gopsutil/v4/cpu"
)

// ort owns one ONNX Runtime model session (and, for GPU text sessions, its
// fixed-shape batch sessions) backed by the process-wide shared ortRuntime.
type ort struct {
	rt           *ortRuntime
	session      uintptr
	providerName string
	assignment   string

	// Fixed-shape GPU text batching state (TensorRT RTX and CUDA).
	batched       bool
	batchMu       sync.Mutex
	batchOpts     uintptr
	modelPathPtr  unsafe.Pointer
	modelPathHold any // keeps the backing slice alive while batchOpts is live
	batchSessions map[int]uintptr
	querySession  uintptr
	log           io.Writer
}

// provider names an execution provider placed ahead of the CPU, as
// SessionOptionsAppendExecutionProvider accepts it.
type provider struct {
	name    string
	options [][2]string
	// profile, when set, records which provider ran each node to a JSON file
	// with this prefix. Tests use it to prove the provider did the work.
	profile string
}

func openORT(library, model string) (*ort, error) {
	return openORTWith(library, model, nil)
}

// openORTWith fails when the provider cannot be appended. Nodes the provider
// rejects still run on the CPU.
func openORTWith(library, model string, accel *provider) (_ *ort, err error) {
	rt, err := acquireORTRuntime(library)
	if err != nil {
		return nil, err
	}
	o := &ort{rt: rt, providerName: cpuProvider}
	defer func() {
		if err != nil {
			err = errors.Join(err, o.Close())
		}
	}()
	var options uintptr
	if err := rt.check(rt.createOptions(&options)); err != nil {
		return nil, err
	}
	defer rt.releaseOptions(options)
	// Basic optimizations preserve FP16 cast nodes and numeric behavior on CPU.
	if err := rt.check(rt.setOptimization(options, 1)); err != nil {
		return nil, err
	}
	if accel != nil {
		o.providerName = accel.name
		// The provider does the work; idle CPU pool threads would only spin.
		if err := rt.check(rt.setIntraOp(options, 1)); err != nil {
			return nil, err
		}
		if err := o.appendExecutionProvider(options, accel); err != nil {
			return nil, err
		}
		if accel.profile != "" {
			prefix, hold, err := modelPath(accel.profile)
			if err != nil {
				return nil, err
			}
			var pin runtime.Pinner
			pin.Pin(prefix)
			err = rt.check(rt.enableProfiling(options, prefix))
			pin.Unpin()
			runtime.KeepAlive(hold)
			if err != nil {
				return nil, err
			}
		}
	} else if err := o.limitThreads(options); err != nil {
		return nil, err
	}
	path, hold, err := modelPath(model)
	if err != nil {
		return nil, err
	}
	var pin runtime.Pinner
	pin.Pin(path)
	defer pin.Unpin()
	defer runtime.KeepAlive(hold)
	if err := rt.check(rt.createSession(rt.env, path, options, &o.session)); err != nil {
		return nil, err
	}
	return o, nil
}

// openORTTensorRTRTX opens a model on NVIDIA's TensorRT RTX execution provider
// plugin loaded into the shared ONNX Runtime 1.32.0 runtime.
func openORTTensorRTRTX(library, model, packDir string, text bool, log io.Writer) (_ *ort, err error) {
	plugin, sysDeps, localDeps, err := tensorRTRTXLibraries(packDir)
	if err != nil {
		return nil, err
	}
	rt, err := acquireORTRuntime(library)
	if err != nil {
		return nil, err
	}
	o := &ort{rt: rt, log: log}
	defer func() {
		if err != nil {
			err = errors.Join(err, o.Close())
		}
	}()
	if err := rt.registerPlugin(tensorRTRTXProvider, plugin, sysDeps, localDeps); err != nil {
		return nil, fmt.Errorf("register TensorRT RTX: %w", err)
	}
	candidates, err := rt.epDevices(tensorRTRTXProvider)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, errors.New("no supported NVIDIA RTX devices")
	}
	var baseOpts uintptr
	if err := rt.check(rt.createOptions(&baseOpts)); err != nil {
		return nil, err
	}
	defer rt.releaseOptions(baseOpts)

	var failures error
	for _, dev := range candidates {
		tryErr := func() error {
			var opts uintptr
			if err := rt.check(rt.cloneOptions(baseOpts, &opts)); err != nil {
				return err
			}
			defer rt.releaseOptions(opts)
			if err := o.configureGPUOptions(opts, false); err != nil {
				return err
			}
			// CPU input/output tensor addresses change each call; disable CUDA
			// graph replay so stale CPU buffers are never replayed.
			key, value := []byte("enable_cuda_graph\x00"), []byte("0\x00")
			keys, values, devices := []*byte{&key[0]}, []*byte{&value[0]}, []uintptr{dev.handle}
			var pin runtime.Pinner
			defer pin.Unpin()
			pin.Pin(&key[0])
			pin.Pin(&value[0])
			pin.Pin(&keys[0])
			pin.Pin(&values[0])
			pin.Pin(&devices[0])
			if err := rt.check(rt.appendProviderV2(opts, rt.env, devices, 1, keys, values, 1)); err != nil {
				return err
			}
			return o.initGPUSession(model, opts, fmt.Sprintf("%s (%s)", tensorRTRTXProvider, dev.name), text)
		}()
		if tryErr == nil {
			return o, nil
		}
		failures = errors.Join(failures, fmt.Errorf("%s: %w", dev.name, tryErr))
	}
	return nil, failures
}

// openORTCUDA opens a model on conda-forge's ONNX Runtime 1.32.0 CUDA 13.4
// build in-process, bounding CUDA arena growth with kSameAsRequested and
// gpuMemLimit (defaulting to defaultCUDAMemLimit when 0).
func openORTCUDA(library, model string, deviceIndex int, gpuMemLimit uint64, text bool, log io.Writer) (_ *ort, err error) {
	if err := prepareLibraryDir(filepath.Dir(library)); err != nil {
		return nil, fmt.Errorf("prepare CUDA library dir: %w", err)
	}
	rt, err := acquireORTRuntime(library)
	if err != nil {
		return nil, err
	}
	o := &ort{rt: rt, log: log}
	defer func() {
		if err != nil {
			err = errors.Join(err, o.Close())
		}
	}()
	if err := rt.pin(); err != nil {
		return nil, err
	}
	var opts uintptr
	if err := rt.check(rt.createOptions(&opts)); err != nil {
		return nil, err
	}
	defer rt.releaseOptions(opts)
	if err := o.configureGPUOptions(opts, true); err != nil {
		return nil, err
	}
	if err := o.appendCUDAProvider(opts, deviceIndex, gpuMemLimit); err != nil {
		return nil, err
	}
	if err := o.initGPUSession(model, opts, fmt.Sprintf("%s (device %d)", cudaProvider, deviceIndex), text); err != nil {
		return nil, fmt.Errorf("initialize CUDA device %d: %w", deviceIndex, err)
	}
	return o, nil
}

func (o *ort) configureGPUOptions(opts uintptr, disableCPUFallback bool) error {
	if err := o.rt.check(o.rt.setOptimization(opts, 99)); err != nil {
		return err
	}
	if err := o.rt.check(o.rt.setIntraOp(opts, 1)); err != nil {
		return err
	}
	configs := [][2]string{
		{"session.intra_op.allow_spinning", "0"},
		{"session.record_ep_graph_assignment_info", "1"},
	}
	if disableCPUFallback {
		configs = append(configs, [2]string{"session.disable_cpu_ep_fallback", "1"})
	}
	for _, cfg := range configs {
		if err := o.rt.check(o.rt.addSessionConfig(opts, cfg[0], cfg[1])); err != nil {
			return err
		}
	}
	return nil
}

func (o *ort) appendCUDAProvider(opts uintptr, deviceIndex int, gpuMemLimit uint64) error {
	if gpuMemLimit == 0 {
		gpuMemLimit = defaultCUDAMemLimit
	}
	var cudaOpts uintptr
	if err := o.rt.check(o.rt.createCUDAOptions(&cudaOpts)); err != nil {
		return err
	}
	defer o.rt.releaseCUDAOptions(cudaOpts)
	pairs := [][2]string{
		{"device_id", strconv.Itoa(deviceIndex)},
		{"arena_extend_strategy", "kSameAsRequested"},
		{"gpu_mem_limit", strconv.FormatUint(gpuMemLimit, 10)},
	}
	var pin runtime.Pinner
	defer pin.Unpin()
	keys := make([]*byte, len(pairs))
	values := make([]*byte, len(pairs))
	for i, pair := range pairs {
		k, v := append([]byte(pair[0]), 0), append([]byte(pair[1]), 0)
		pin.Pin(&k[0])
		pin.Pin(&v[0])
		keys[i], values[i] = &k[0], &v[0]
	}
	pin.Pin(&keys[0])
	pin.Pin(&values[0])
	if err := o.rt.check(o.rt.updateCUDAOptions(cudaOpts, keys, values, uintptr(len(pairs)))); err != nil {
		return err
	}
	return o.rt.check(o.rt.appendCUDAv2(opts, cudaOpts))
}

func (o *ort) initGPUSession(model string, opts uintptr, providerName string, text bool) error {
	pathPtr, hold, err := modelPath(model)
	if err != nil {
		return err
	}
	var retainedOpts uintptr
	if text {
		if err := o.rt.check(o.rt.cloneOptions(opts, &retainedOpts)); err != nil {
			return err
		}
		for _, dim := range []struct {
			name  string
			value int64
		}{{"batch_size", 1}, {"sequence_length", 128}} {
			if err := o.rt.check(o.rt.addFreeDimOverride(opts, dim.name, dim.value)); err != nil {
				o.rt.releaseOptions(retainedOpts)
				return err
			}
		}
	}
	var pin runtime.Pinner
	pin.Pin(pathPtr)
	var session uintptr
	createErr := o.rt.check(o.rt.createSession(o.rt.env, pathPtr, opts, &session))
	pin.Unpin()
	if createErr != nil {
		if session != 0 {
			o.rt.releaseSession(session)
		}
		if retainedOpts != 0 {
			o.rt.releaseOptions(retainedOpts)
		}
		return createErr
	}
	gpu, cpu, err := o.rt.assignmentCounts(session)
	if err != nil {
		o.rt.releaseSession(session)
		if retainedOpts != 0 {
			o.rt.releaseOptions(retainedOpts)
		}
		return err
	}
	if gpu == 0 {
		o.rt.releaseSession(session)
		if retainedOpts != 0 {
			o.rt.releaseOptions(retainedOpts)
		}
		return fmt.Errorf("%s accepted no GPU nodes", providerName)
	}
	o.providerName = providerName
	o.assignment = fmt.Sprintf("nodes GPU=%d CPU=%d", gpu, cpu)
	if text {
		o.batched = true
		o.batchOpts = retainedOpts
		o.modelPathPtr = pathPtr
		o.modelPathHold = hold
		o.querySession = session
		o.batchSessions = make(map[int]uintptr)
	} else {
		o.session = session
	}
	return nil
}

func tensorRTRTXLibraries(packDir string) (plugin string, sysDeps, localDeps []string, err error) {
	switch runtime.GOOS {
	case "windows":
		plugin = filepath.Join(packDir, "onnxruntime_providers_nv_tensorrt_rtx.dll")
		if _, statErr := os.Stat(plugin); statErr != nil {
			return "", nil, nil, statErr
		}
		sysDeps = []string{"nvcuda.dll"}
		for _, name := range []string{"cudart64_13.dll", "tensorrt_rtx_1_8.dll", "tensorrt_onnxparser_rtx_1_8.dll", "tensorrt_plugins.dll"} {
			localDeps = append(localDeps, filepath.Join(packDir, name))
		}
		return plugin, sysDeps, localDeps, nil
	case "linux":
		plugin = filepath.Join(packDir, "libonnxruntime_providers_nv_tensorrt_rtx.so")
		if _, statErr := os.Stat(plugin); statErr != nil {
			return "", nil, nil, statErr
		}
		sysDeps = []string{"libcuda.so.1"}
		// Follow NVIDIA's wheel preload order; accept either SONAME symlink or
		// versioned filename.
		for _, candidates := range [][]string{
			{"libcudart.so.13", "libcudart.so.13.5.18"},
			{"libtensorrt_rtx.so.1", "libtensorrt_rtx.so.1.8.1"},
			{"libtensorrt_onnxparser_rtx.so.1", "libtensorrt_onnxparser_rtx.so.1.8.1"},
			{"libtensorrt_plugins.so"},
			{"libtensorrt_shim.so"},
		} {
			chosen := filepath.Join(packDir, candidates[0])
			for _, name := range candidates {
				if _, statErr := os.Stat(filepath.Join(packDir, name)); statErr == nil {
					chosen = filepath.Join(packDir, name)
					break
				}
			}
			localDeps = append(localDeps, chosen)
		}
		return plugin, sysDeps, localDeps, nil
	default:
		return "", nil, nil, fmt.Errorf("TensorRT RTX is unsupported on %s", runtime.GOOS)
	}
}

// cpuThreadLimit returns the bounded intra-op thread count for this host, or 0
// when no CPU limit is tighter than the physical core count.
func cpuThreadLimit() (int, error) {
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

// limitThreads applies CPU limits, which ORT's default thread count ignores.
func (o *ort) limitThreads(options uintptr) error {
	n, err := cpuThreadLimit()
	if err != nil {
		return err
	}
	if n > 0 {
		return o.rt.check(o.rt.setIntraOp(options, int32(n)))
	}
	return nil
}

func (o *ort) appendExecutionProvider(options uintptr, p *provider) error {
	var pin runtime.Pinner
	defer pin.Unpin()
	keys := make([]*byte, len(p.options))
	values := make([]*byte, len(p.options))
	for i, option := range p.options {
		key, value := append([]byte(option[0]), 0), append([]byte(option[1]), 0)
		pin.Pin(&key[0])
		pin.Pin(&value[0])
		keys[i], values[i] = &key[0], &value[0]
	}
	if len(keys) > 0 {
		pin.Pin(&keys[0])
		pin.Pin(&values[0])
	}
	return o.rt.check(o.rt.appendProvider(options, p.name, keys, values, uintptr(len(keys))))
}

func intraOpThreads(allowed, quota, physical int) int {
	if quota > 0 {
		allowed = min(allowed, quota)
	}
	if allowed < physical {
		return allowed
	}
	return 0
}

func (o *ort) placement() string {
	if o.assignment != "" {
		return o.providerName + " (" + o.assignment + ")"
	}
	return o.providerName
}

// stopProfiling writes the profile of a session opened with provider.profile
// and returns the file's path.
func (o *ort) stopProfiling() (string, error) {
	var name *byte
	if err := o.rt.check(o.rt.endProfiling(o.session, o.rt.allocator, &name)); err != nil {
		return "", err
	}
	if name == nil {
		return "", errors.New("ONNX Runtime returned no profile file")
	}
	path := cString(name)
	return path, o.rt.check(o.rt.allocatorFree(o.rt.allocator, unsafe.Pointer(name)))
}

func (o *ort) Close() error {
	if o.rt == nil {
		return nil
	}
	if o.querySession != 0 {
		o.rt.releaseSession(o.querySession)
		o.querySession = 0
	}
	for length, session := range o.batchSessions {
		if session != 0 {
			o.rt.releaseSession(session)
		}
		delete(o.batchSessions, length)
	}
	if o.batchOpts != 0 {
		o.rt.releaseOptions(o.batchOpts)
		o.batchOpts = 0
	}
	if o.session != 0 {
		o.rt.releaseSession(o.session)
		o.session = 0
	}
	rt := o.rt
	o.rt = nil
	return rt.release()
}

func (o *ort) tensor(values []int) (uintptr, error) {
	var value uintptr
	if err := o.rt.check(o.rt.createTensor(o.rt.allocator, []int64{1, int64(len(values))}, 2, 7, &value)); err != nil {
		return 0, err
	}
	var data unsafe.Pointer
	if err := o.rt.check(o.rt.tensorData(value, &data)); err != nil {
		o.rt.releaseValue(value)
		return 0, err
	}
	tensor := unsafe.Slice((*int64)(data), len(values))
	for i := range values {
		tensor[i] = int64(values[i])
	}
	return value, nil
}

func (o *ort) infer(ctx context.Context, ids []int) ([]float32, error) {
	if o.batched {
		out, err := o.inferBatch(ctx, [][]int{ids})
		if err != nil {
			return nil, err
		}
		return out[0], nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	values := make([]uintptr, 0, 3)
	defer func() {
		for _, v := range values {
			o.rt.releaseValue(v)
		}
	}()
	mask := make([]int, len(ids))
	for i := range mask {
		mask[i] = 1
	}
	for _, input := range [][]int{ids, mask, make([]int, len(ids))} {
		value, err := o.tensor(input)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	names := [][]byte{[]byte("input_ids\x00"), []byte("attention_mask\x00"), []byte("token_type_ids\x00"), []byte("last_hidden_state\x00")}
	var pin runtime.Pinner
	defer pin.Unpin()
	pointers := make([]*byte, len(names))
	for i := range names {
		pin.Pin(&names[i][0])
		pointers[i] = &names[i][0]
	}
	pin.Pin(&pointers[0])
	var output uintptr
	status := o.rt.run(o.session, 0, pointers[:3], values, 3, pointers[3:], 1, &output)
	if output != 0 {
		defer o.rt.releaseValue(output)
	}
	if err := o.rt.check(status); err != nil {
		return nil, err
	}
	var data unsafe.Pointer
	if err := o.rt.check(o.rt.tensorData(output, &data)); err != nil {
		return nil, err
	}
	hidden := unsafe.Slice((*float32)(data), len(ids)*768)
	pooled := make([]float32, 768)
	for i := range ids {
		for j := range pooled {
			pooled[j] += hidden[i*768+j] / float32(len(ids))
		}
	}
	return pooled, nil
}

// inferFloat reuses the runtime for image tensors and named detector outputs.
func (o *ort) inferFloat(ctx context.Context, input string, shape []int64, pixels []float32, names []string, lengths []int) ([][]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var value uintptr
	if err := o.rt.check(o.rt.createTensor(o.rt.allocator, shape, uintptr(len(shape)), 1, &value)); err != nil {
		return nil, err
	}
	defer o.rt.releaseValue(value)
	var data unsafe.Pointer
	if err := o.rt.check(o.rt.tensorData(value, &data)); err != nil {
		return nil, err
	}
	copy(unsafe.Slice((*float32)(data), len(pixels)), pixels)
	var pin runtime.Pinner
	defer pin.Unpin()
	pointers := make([]*byte, len(names)+1)
	for i, name := range append([]string{input}, names...) {
		bytes := append([]byte(name), 0)
		pin.Pin(&bytes[0])
		pointers[i] = &bytes[0]
	}
	pin.Pin(&pointers[0])
	values := []uintptr{value}
	outputs := make([]uintptr, len(names))
	pin.Pin(&outputs[0])
	defer func() {
		for _, output := range outputs {
			if output != 0 {
				o.rt.releaseValue(output)
			}
		}
	}()
	if err := o.rt.check(o.rt.run(o.session, 0, pointers[:1], values, 1, pointers[1:], uintptr(len(names)), &outputs[0])); err != nil {
		return nil, err
	}
	out := make([][]float32, len(names))
	for i, output := range outputs {
		if err := o.rt.check(o.rt.tensorData(output, &data)); err != nil {
			return nil, err
		}
		out[i] = append([]float32(nil), unsafe.Slice((*float32)(data), lengths[i])...)
	}
	return out, ctx.Err()
}

// cString copies a NUL-terminated C string.
func cString(p *byte) string {
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}
