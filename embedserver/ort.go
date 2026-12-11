package embedserver

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/shirou/gopsutil/v4/cpu"
)

// OrtApi indices require a runtime providing API 23 or newer, tested with 1.32.0.
type ort struct {
	createOptions, getAllocator func(*uintptr) uintptr

	library, env, session, allocator uintptr
	errorMessage                     func(uintptr) string
	createEnv                        func(int32, string, *uintptr) uintptr
	createSession                    func(uintptr, unsafe.Pointer, uintptr, *uintptr) uintptr
	run                              func(uintptr, uintptr, []*byte, []uintptr, uintptr, []*byte, uintptr, *uintptr) uintptr
	setOptimization                  func(uintptr, int32) uintptr
	setIntraOp                       func(uintptr, int32) uintptr
	createTensor                     func(uintptr, []int64, uintptr, int32, *uintptr) uintptr
	tensorData                       func(uintptr, *unsafe.Pointer) uintptr
	appendProvider                   func(uintptr, string, []*byte, []*byte, uintptr) uintptr
	enableProfiling                  func(uintptr, unsafe.Pointer) uintptr
	endProfiling                     func(uintptr, uintptr, **byte) uintptr
	allocatorFree                    func(uintptr, unsafe.Pointer) uintptr

	releaseEnv, releaseStatus, releaseSession, releaseValue, releaseOptions func(uintptr)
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
	o := new(ort)
	o.library, err = openLibrary(library)
	if err != nil {
		return nil, fmt.Errorf("load ONNX Runtime: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, o.Close())
		}
	}()
	symbol, err := librarySymbol(o.library, "OrtGetApiBase")
	if err != nil {
		return nil, err
	}
	var base func() unsafe.Pointer
	purego.RegisterFunc(&base, symbol)
	b := (*uintptr)(base())
	var getAPI func(uint32) unsafe.Pointer
	purego.RegisterFunc(&getAPI, *b)
	table := getAPI(23)
	if table == nil {
		return nil, errors.New("ONNX Runtime API 23 unavailable")
	}
	api := unsafe.Slice((*uintptr)(table), 217)
	purego.RegisterFunc(&o.errorMessage, api[2])     // GetErrorMessage
	purego.RegisterFunc(&o.createEnv, api[3])        // CreateEnv
	purego.RegisterFunc(&o.createSession, api[7])    // CreateSession
	purego.RegisterFunc(&o.run, api[9])              // Run
	purego.RegisterFunc(&o.createOptions, api[10])   // CreateSessionOptions
	purego.RegisterFunc(&o.enableProfiling, api[14]) // EnableProfiling
	purego.RegisterFunc(&o.setOptimization, api[23]) // SetSessionGraphOptimizationLevel
	purego.RegisterFunc(&o.setIntraOp, api[24])      // SetIntraOpNumThreads
	purego.RegisterFunc(&o.createTensor, api[48])    // CreateTensorAsOrtValue
	purego.RegisterFunc(&o.tensorData, api[51])      // GetTensorMutableData
	purego.RegisterFunc(&o.allocatorFree, api[76])   // AllocatorFree
	purego.RegisterFunc(&o.getAllocator, api[78])    // GetAllocatorWithDefaultOptions
	purego.RegisterFunc(&o.releaseEnv, api[92])      // ReleaseEnv
	purego.RegisterFunc(&o.releaseStatus, api[93])   // ReleaseStatus
	purego.RegisterFunc(&o.releaseSession, api[95])  // ReleaseSession
	purego.RegisterFunc(&o.releaseValue, api[96])    // ReleaseValue
	purego.RegisterFunc(&o.releaseOptions, api[100]) // ReleaseSessionOptions
	purego.RegisterFunc(&o.endProfiling, api[110])   // SessionEndProfiling
	purego.RegisterFunc(&o.appendProvider, api[216]) // SessionOptionsAppendExecutionProvider
	if err := o.check(o.createEnv(3, "kit-embed", &o.env)); err != nil {
		return nil, err
	}
	var options uintptr
	if err := o.check(o.createOptions(&options)); err != nil {
		return nil, err
	}
	defer o.releaseOptions(options)
	// Extended layer-normalization fusion in 1.23.2 cannot load this FP16
	// graph. Basic optimizations preserve its cast nodes and numeric behavior.
	if err := o.check(o.setOptimization(options, 1)); err != nil {
		return nil, err
	}
	if accel != nil {
		// The provider does the work; idle CPU pool threads would only spin.
		if err := o.check(o.setIntraOp(options, 1)); err != nil {
			return nil, err
		}
		if err := o.appendExecutionProvider(options, accel); err != nil {
			return nil, err
		}
		if accel.profile != "" {
			// The prefix is an ORTCHAR_T path: UTF-16 on Windows.
			prefix, err := modelPath(accel.profile)
			if err != nil {
				return nil, err
			}
			var pin runtime.Pinner
			pin.Pin(prefix)
			err = o.check(o.enableProfiling(options, prefix))
			pin.Unpin()
			if err != nil {
				return nil, err
			}
		}
	} else if err := o.limitThreads(options); err != nil {
		return nil, err
	}
	path, err := modelPath(model)
	if err != nil {
		return nil, err
	}
	var pin runtime.Pinner
	pin.Pin(path)
	defer pin.Unpin()
	if err := o.check(o.createSession(o.env, path, options, &o.session)); err != nil {
		return nil, err
	}
	if err := o.check(o.getAllocator(&o.allocator)); err != nil {
		return nil, err
	}
	return o, nil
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
		return o.check(o.setIntraOp(options, int32(n)))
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
	return o.check(o.appendProvider(options, p.name, keys, values, uintptr(len(keys))))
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

func (o *ort) check(status uintptr) error {
	if status == 0 {
		return nil
	}
	message := o.errorMessage(status)
	o.releaseStatus(status)
	return fmt.Errorf("ONNX Runtime: %s", message)
}

// stopProfiling writes the profile of a session opened with provider.profile
// and returns the file's path.
func (o *ort) stopProfiling() (string, error) {
	var name *byte
	if err := o.check(o.endProfiling(o.session, o.allocator, &name)); err != nil {
		return "", err
	}
	if name == nil {
		return "", errors.New("ONNX Runtime returned no profile file")
	}
	path := cString(name)
	return path, o.check(o.allocatorFree(o.allocator, unsafe.Pointer(name)))
}

func (o *ort) Close() error {
	if o.session != 0 {
		o.releaseSession(o.session)
	}
	if o.env != 0 {
		o.releaseEnv(o.env)
	}
	return closeLibrary(o.library)
}

func (o *ort) tensor(values []int) (uintptr, error) {
	var value uintptr
	if err := o.check(o.createTensor(o.allocator, []int64{1, int64(len(values))}, 2, 7, &value)); err != nil {
		return 0, err
	}
	var data unsafe.Pointer
	if err := o.check(o.tensorData(value, &data)); err != nil {
		o.releaseValue(value)
		return 0, err
	}
	tensor := unsafe.Slice((*int64)(data), len(values))
	for i := range values {
		tensor[i] = int64(values[i])
	}
	return value, nil
}

func (o *ort) infer(ctx context.Context, ids []int) ([]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	values := make([]uintptr, 0, 3)
	defer func() {
		for _, v := range values {
			o.releaseValue(v)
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
	status := o.run(o.session, 0, pointers[:3], values, 3, pointers[3:], 1, &output)
	defer o.releaseValue(output)
	if err := o.check(status); err != nil {
		return nil, err
	}
	var data unsafe.Pointer
	if err := o.check(o.tensorData(output, &data)); err != nil {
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
	if err := o.check(o.createTensor(o.allocator, shape, uintptr(len(shape)), 1, &value)); err != nil {
		return nil, err
	}
	defer o.releaseValue(value)
	var data unsafe.Pointer
	if err := o.check(o.tensorData(value, &data)); err != nil {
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
				o.releaseValue(output)
			}
		}
	}()
	if err := o.check(o.run(o.session, 0, pointers[:1], values, 1, pointers[1:], uintptr(len(names)), &outputs[0])); err != nil {
		return nil, err
	}
	out := make([][]float32, len(names))
	for i, output := range outputs {
		if err := o.check(o.tensorData(output, &data)); err != nil {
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
