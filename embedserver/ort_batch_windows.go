package embedserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"unsafe"

	"github.com/ebitengine/purego"
)

const windowsBatchTokens = 4096

func (o *ort) batchTokens() int {
	if o.remote != nil || o.platform.rtx || o.cudaOnly {
		return windowsBatchTokens
	}
	return 0 // DirectML and CPU keep their proven, serialized single-input path.
}

// windowsTextBucket bounds both resident engines and padded work: exactly five
// shapes, each at most 4096 tokens. CUDA never reaches its B>8/L2048 memory cliff.
func windowsTextBucket(tokens int) (batch, length int) {
	length = max(128, directMLTextLength(tokens))
	return min(32, windowsBatchTokens/length), length
}

// inferBatch preserves input order while splitting mixed lengths into fixed
// buckets. The shared queue runs two calls at once. Run is serialized, then the
// lock is released while its independently owned OrtValue is pooled on the CPU;
// another call can run on the GPU without overwriting that output.
func (o *ort) inferBatch(ctx context.Context, ids [][]int) ([][]float32, error) {
	if err := validateNativeTextBatch(ids); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.remote != nil {
		reply, err := o.remote.call(ctx, nativeRequest{TokenBatch: ids})
		if err != nil {
			return nil, err
		}
		if len(reply.Values) != len(ids) {
			return nil, errors.New("invalid native text batch response")
		}
		for _, vector := range reply.Values {
			if len(vector) != 768 {
				return nil, errors.New("invalid native text batch vector")
			}
		}
		return reply.Values, nil
	}
	if o.batchTokens() == 0 {
		o.platform.native.Lock()
		defer o.platform.native.Unlock()
		out := make([][]float32, len(ids))
		for i, input := range ids {
			vector, err := o.infer(ctx, input)
			if err != nil {
				return nil, err
			}
			out[i] = vector
		}
		return out, nil
	}
	groups := make(map[int][]int)
	for i, input := range ids {
		_, length := windowsTextBucket(len(input))
		groups[length] = append(groups[length], i)
	}
	out := make([][]float32, len(ids))
	// Stable bucket order makes startup reproducible across concurrent requests.
	for _, length := range []int{128, 256, 512, 1024, 2048} {
		indices := groups[length]
		batch, _ := windowsTextBucket(length)
		for len(indices) > 0 {
			rows := indices[:min(batch, len(indices))]
			inputs := make([][]int, len(rows))
			for i, index := range rows {
				inputs[i] = ids[index]
			}
			nativeBatch := batch
			if len(rows) == 1 && length == 128 {
				// An isolated query must not pay for 31 duplicate rows. This
				// also applies to the short row of a mixed indexing/query batch.
				nativeBatch = 1
			}
			vectors, err := o.runTextBatch(ctx, inputs, nativeBatch, length)
			if err != nil {
				return nil, err
			}
			for i, index := range rows {
				out[index] = vectors[i]
			}
			indices = indices[len(rows):]
		}
	}
	return out, ctx.Err()
}

func (o *ort) batchSession(batch, length int) (uintptr, error) {
	if batch == 1 && o.platform.query != 0 {
		return o.platform.query, nil
	}
	if session := o.platform.batches[length]; batch != 1 && session != 0 {
		return session, nil
	}
	api := unsafe.Slice((*uintptr)(o.platform.table), 131)
	var clone func(uintptr, *uintptr) uintptr
	var override func(uintptr, string, int64) uintptr
	purego.RegisterFunc(&clone, api[12])
	purego.RegisterFunc(&override, api[124])
	var options uintptr
	if err := o.check(clone(o.platform.options, &options)); err != nil {
		return 0, err
	}
	defer o.releaseOptions(options)
	for name, value := range map[string]int64{"batch_size": int64(batch), "sequence_length": int64(length)} {
		if err := o.check(override(options, name, value)); err != nil {
			return 0, err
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
		return 0, fmt.Errorf("specialize %s batch=%d tokens=%d: %w", o.platform.provider, batch, length, err)
	}
	gpu, cpu, err := o.assignmentCounts(o.platform.table, session)
	if err != nil || gpu == 0 {
		o.releaseSession(session)
		if err == nil {
			err = errors.New("text batch accepted no GPU nodes")
		}
		return 0, err
	}
	if o.platform.batches == nil {
		o.platform.batches = make(map[int]uintptr)
		// The single-input constructor proves GPU readiness. Batched inference
		// replaces its two-length LRU with the five persistent batch engines.
		for _, cached := range o.platform.text {
			o.releaseSession(cached.session)
		}
		o.platform.text = nil
	}
	if batch == 1 {
		o.platform.query = session
	} else {
		o.platform.batches[length] = session
	}
	fmt.Fprintf(os.Stderr, "kennembed: text batch=%d tokens=%d %s\n", batch, length, assignmentDescription(gpu, cpu))
	return session, nil
}

func (o *ort) textBatchTensor(ids [][]int, batch, length, kind int) (uintptr, error) {
	var value uintptr
	if err := o.check(o.createTensor(o.allocator, []int64{int64(batch), int64(length)}, 2, 7, &value)); err != nil {
		return 0, err
	}
	var data unsafe.Pointer
	if err := o.check(o.tensorData(value, &data)); err != nil {
		o.releaseValue(value)
		return 0, err
	}
	target := unsafe.Slice((*int64)(data), batch*length)
	clear(target)
	for row := range batch {
		// Duplicate a valid row for unused slots; an entirely masked row can
		// produce NaNs in attention. Dummy rows are never returned or pooled.
		input := ids[min(row, len(ids)-1)]
		for col, token := range input {
			switch kind {
			case 0:
				target[row*length+col] = int64(token)
			case 1:
				target[row*length+col] = 1
			}
		}
	}
	return value, nil
}

// runTextBatch holds native only through Run. Output retains ownership until
// CPU pooling finishes, allowing the other batch worker to run in parallel.
func (o *ort) runTextBatch(ctx context.Context, ids [][]int, batch, length int) ([][]float32, error) {
	var output uintptr
	err := func() error {
		o.platform.native.Lock()
		defer o.platform.native.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		session, err := o.batchSession(batch, length)
		if err != nil {
			return err
		}
		values := make([]uintptr, 0, 3)
		defer func() {
			for _, value := range values {
				o.releaseValue(value)
			}
		}()
		for kind := range 3 {
			value, err := o.textBatchTensor(ids, batch, length, kind)
			if err != nil {
				return err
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
		return o.check(o.run(session, 0, pointers[:3], values, 3, pointers[3:], 1, &output))
	}()
	if output != 0 {
		defer o.releaseValue(output)
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Check the native allocation before constructing an unsafe slice.
	api := unsafe.Slice((*uintptr)(o.platform.table), 101)
	var shape func(uintptr, *uintptr) uintptr
	var count func(uintptr, *uintptr) uintptr
	var releaseShape func(uintptr)
	purego.RegisterFunc(&shape, api[65])
	purego.RegisterFunc(&count, api[64])
	purego.RegisterFunc(&releaseShape, api[99])
	var info, elements uintptr
	if err := o.check(shape(output, &info)); err != nil {
		return nil, err
	}
	defer releaseShape(info)
	if err := o.check(count(info, &elements)); err != nil {
		return nil, err
	}
	if elements != uintptr(batch*length*768) {
		return nil, fmt.Errorf("invalid text batch output: got %d elements, want %d", elements, batch*length*768)
	}
	var data unsafe.Pointer
	if err := o.check(o.tensorData(output, &data)); err != nil {
		return nil, err
	}
	hidden := unsafe.Slice((*float32)(data), int(elements))
	out := make([][]float32, len(ids))
	for row, input := range ids {
		pooled := make([]float32, 768)
		for pos := range input {
			for j := range pooled {
				pooled[j] += hidden[(row*length+pos)*768+j] / float32(len(input))
			}
		}
		out[row] = pooled
	}
	return out, ctx.Err()
}
