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

// OrtApi indices require a runtime providing API 23 or newer, tested with
// 1.23.2 and 1.32.0.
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
	createSessionFromArray           func(uintptr, []byte, uintptr, uintptr, *uintptr) uintptr
	addConfig                        func(uintptr, string, string) uintptr
	overrideDimension                func(uintptr, string, int64) uintptr
	appendProvider                   func(uintptr, string, []*byte, []*byte, uintptr) uintptr

	// length is the static sequence length a session was built for. Zero
	// means the session accepts any length.
	length int

	releaseEnv, releaseStatus, releaseSession, releaseValue, releaseOptions func(uintptr)
}

// sessionSpec builds a session from a serialized graph with static
// dimensions and an execution provider. Callers own the fallback to a plain
// CPU session when it fails.
type sessionSpec struct {
	model    []byte
	length   int         // sequence_length; batch_size becomes 1
	threads  int         // intra-op threads, replacing the CPU default
	provider string      // as named by SessionOptionsAppendExecutionProvider
	options  [][2]string // provider options
	config   [][2]string // session configuration entries
}

func openORT(library, model string) (*ort, error) {
	return openSession(library, model, nil)
}

func openSession(library, model string, spec *sessionSpec) (_ *ort, err error) {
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
	purego.RegisterFunc(&o.errorMessage, api[2])
	purego.RegisterFunc(&o.createEnv, api[3])
	purego.RegisterFunc(&o.createSession, api[7])
	purego.RegisterFunc(&o.createSessionFromArray, api[8])
	purego.RegisterFunc(&o.run, api[9])
	purego.RegisterFunc(&o.createOptions, api[10])
	purego.RegisterFunc(&o.setOptimization, api[23])
	purego.RegisterFunc(&o.setIntraOp, api[24])
	purego.RegisterFunc(&o.createTensor, api[48])
	purego.RegisterFunc(&o.tensorData, api[51])
	purego.RegisterFunc(&o.getAllocator, api[78])
	purego.RegisterFunc(&o.releaseEnv, api[92])
	purego.RegisterFunc(&o.releaseStatus, api[93])
	purego.RegisterFunc(&o.releaseSession, api[95])
	purego.RegisterFunc(&o.releaseValue, api[96])
	purego.RegisterFunc(&o.releaseOptions, api[100])
	purego.RegisterFunc(&o.overrideDimension, api[124])
	purego.RegisterFunc(&o.addConfig, api[130])
	purego.RegisterFunc(&o.appendProvider, api[216])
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
	// ORT's default thread count ignores CPU limits.
	quota, err := cgroupCPULimit()
	if err != nil {
		return nil, fmt.Errorf("read CPU quota: %w", err)
	}
	physical, err := cpu.Counts(false)
	if err != nil || physical <= 0 {
		physical = runtime.NumCPU()
	}
	if n := intraOpThreads(runtime.GOMAXPROCS(0), quota, physical); n > 0 {
		if err := o.check(o.setIntraOp(options, int32(n))); err != nil {
			return nil, err
		}
	}
	if spec != nil {
		if err := o.configure(options, spec); err != nil {
			return nil, err
		}
		o.length = spec.length
		if err := o.check(o.createSessionFromArray(o.env, spec.model, uintptr(len(spec.model)), options, &o.session)); err != nil {
			return nil, err
		}
	} else {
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
	}
	if err := o.check(o.getAllocator(&o.allocator)); err != nil {
		return nil, err
	}
	return o, nil
}

func (o *ort) configure(options uintptr, spec *sessionSpec) error {
	if spec.threads > 0 {
		if err := o.check(o.setIntraOp(options, int32(spec.threads))); err != nil {
			return err
		}
	}
	if spec.length > 0 {
		for _, dim := range []struct {
			name  string
			value int64
		}{{"batch_size", 1}, {"sequence_length", int64(spec.length)}} {
			if err := o.check(o.overrideDimension(options, dim.name, dim.value)); err != nil {
				return err
			}
		}
	}
	for _, entry := range spec.config {
		if err := o.check(o.addConfig(options, entry[0], entry[1])); err != nil {
			return err
		}
	}
	if spec.provider == "" {
		return nil
	}
	var pin runtime.Pinner
	defer pin.Unpin()
	keys := make([]*byte, len(spec.options))
	values := make([]*byte, len(spec.options))
	for i, option := range spec.options {
		key, value := append([]byte(option[0]), 0), append([]byte(option[1]), 0)
		pin.Pin(&key[0])
		pin.Pin(&value[0])
		keys[i], values[i] = &key[0], &value[0]
	}
	if len(keys) > 0 {
		pin.Pin(&keys[0])
		pin.Pin(&values[0])
	}
	return o.check(o.appendProvider(options, spec.provider, keys, values, uintptr(len(keys))))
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
	n := len(ids)
	if o.length > 0 {
		// Static sessions take padding that the attention mask hides.
		if n > o.length {
			return nil, fmt.Errorf("%d tokens exceed the %d-token session", n, o.length)
		}
		ids = append(ids[:n:n], make([]int, o.length-n)...)
	}
	mask := make([]int, len(ids))
	for i := range n {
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
	for i := range n {
		for j := range pooled {
			pooled[j] += hidden[i*768+j] / float32(n)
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
