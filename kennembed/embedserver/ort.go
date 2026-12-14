package embedserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"github.com/shirou/gopsutil/v4/cpu"
)

// ort owns one ONNX Runtime image model session backed by the process-wide
// shared ortRuntime. Text models run through llama.cpp instead.
type ort struct {
	gpu          slots
	rt           *ortRuntime
	session      uintptr
	providerName string
	assignment   string
	log          io.Writer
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

// openORTTensorRTRTX opens a face model on NVIDIA's TensorRT RTX execution
// provider plugin loaded into the shared ONNX Runtime 1.32.0 runtime.
func openORTTensorRTRTX(library, model, packDir string, log io.Writer) (_ *ort, err error) {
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
			if err := o.configureGPUOptions(opts); err != nil {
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
			return o.initGPUSession(model, opts, fmt.Sprintf("%s (%s)", tensorRTRTXProvider, dev.name))
		}()
		if tryErr == nil {
			return o, nil
		}
		failures = errors.Join(failures, fmt.Errorf("%s: %w", dev.name, tryErr))
	}
	return nil, failures
}

func (o *ort) configureGPUOptions(opts uintptr) error {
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
	for _, cfg := range configs {
		if err := o.rt.check(o.rt.addSessionConfig(opts, cfg[0], cfg[1])); err != nil {
			return err
		}
	}
	return nil
}

func (o *ort) initGPUSession(model string, opts uintptr, providerName string) error {
	pathPtr, hold, err := modelPath(model)
	if err != nil {
		return err
	}
	var pin runtime.Pinner
	pin.Pin(pathPtr)
	var session uintptr
	createErr := o.rt.check(o.rt.createSession(o.rt.env, pathPtr, opts, &session))
	pin.Unpin()
	runtime.KeepAlive(hold)
	if createErr != nil {
		if session != 0 {
			o.rt.releaseSession(session)
		}
		return createErr
	}
	gpu, cpuCount, err := o.rt.assignmentCounts(session)
	if err != nil {
		o.rt.releaseSession(session)
		return err
	}
	if gpu == 0 {
		o.rt.releaseSession(session)
		return fmt.Errorf("%s accepted no GPU nodes", providerName)
	}
	o.providerName = providerName
	o.assignment = fmt.Sprintf("nodes GPU=%d CPU=%d", gpu, cpuCount)
	o.session = session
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
		// Follow NVIDIA's wheel preload order directly on the extracted files.
		for _, name := range []string{
			"libcudart.so.13.5.18",
			"libtensorrt_rtx.so.1.8.1",
			"libtensorrt_onnxparser_rtx.so.1.8.1",
			"libtensorrt_plugins.so",
			"libtensorrt_shim.so",
		} {
			localDeps = append(localDeps, filepath.Join(packDir, name))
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

func (o *ort) Close() error {
	if o.rt == nil {
		return nil
	}
	if o.session != 0 {
		o.rt.releaseSession(o.session)
		o.session = 0
	}
	rt := o.rt
	o.rt = nil
	return rt.release()
}

// inferFloat runs image tensors and returns named detector/recognizer outputs.
func (o *ort) inferFloat(ctx context.Context, input string, shape []int64, pixels []float32, names []string, lengths []int) ([][]float32, error) {
	return o.runFloat(ctx, input, shape, pixels, names, lengths, nil)
}

func (o *ort) runFloat(ctx context.Context, input string, shape []int64, pixels []float32, names []string, lengths []int, outputShape []int64) ([][]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.providerName != cpuProvider {
		if err := o.gpu.acquire(ctx); err != nil {
			return nil, err
		}
		defer o.gpu.release()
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
	if outputShape != nil {
		if err := o.rt.check(o.rt.createTensor(o.rt.allocator, outputShape, uintptr(len(outputShape)), 1, &outputs[0])); err != nil {
			return nil, err
		}
	}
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
