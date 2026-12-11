package embedserver

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"unsafe"
)

const ortBatchTokens = 4096

func (o *ort) batchTokens() int {
	if o.batched {
		return ortBatchTokens
	}
	return 0
}

// ortTextBucket maps a token count to one of five fixed (batch, length) shapes,
// each at most 4096 tokens, bounding compiled engines and GPU memory.
func ortTextBucket(tokens int) (batch, length int) {
	length = 128
	for length < tokens && length < 2048 {
		length *= 2
	}
	return min(32, ortBatchTokens/length), length
}

func validateORTTextBatch(ids [][]int) error {
	if len(ids) == 0 || len(ids) > maxBatchInputs {
		return fmt.Errorf("ONNX Runtime accepts 1 to %d inputs per call, got %d", maxBatchInputs, len(ids))
	}
	tokens := 0
	for _, input := range ids {
		if len(input) == 0 || len(input) > 2048 {
			return fmt.Errorf("ONNX Runtime text input length %d out of range", len(input))
		}
		tokens += len(input)
	}
	if tokens > ortBatchTokens {
		return fmt.Errorf("ONNX Runtime accepts at most %d tokens per call, got %d", ortBatchTokens, tokens)
	}
	return nil
}

// inferBatch preserves input order while splitting mixed lengths into fixed
// buckets. Native Run is serialized under batchMu, then the lock is released
// while the independently owned OrtValue is mean-pooled on the CPU.
func (o *ort) inferBatch(ctx context.Context, ids [][]int) ([][]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !o.batched {
		o.batchMu.Lock()
		defer o.batchMu.Unlock()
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
	if err := validateORTTextBatch(ids); err != nil {
		return nil, err
	}
	groups := make(map[int][]int)
	for i, input := range ids {
		_, length := ortTextBucket(len(input))
		groups[length] = append(groups[length], i)
	}
	out := make([][]float32, len(ids))
	for _, length := range []int{128, 256, 512, 1024, 2048} {
		indices := groups[length]
		batch, _ := ortTextBucket(length)
		for len(indices) > 0 {
			rows := indices[:min(batch, len(indices))]
			inputs := make([][]int, len(rows))
			for i, index := range rows {
				inputs[i] = ids[index]
			}
			nativeBatch := batch
			if len(rows) == 1 && length == 128 {
				// Avoid padding a lone short query to 32 rows.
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
	if batch == 1 && length == 128 && o.querySession != 0 {
		return o.querySession, nil
	}
	if session := o.batchSessions[length]; batch != 1 && session != 0 {
		return session, nil
	}
	var options uintptr
	if err := o.rt.check(o.rt.cloneOptions(o.batchOpts, &options)); err != nil {
		return 0, err
	}
	defer o.rt.releaseOptions(options)
	for _, dim := range []struct {
		name  string
		value int64
	}{{"batch_size", int64(batch)}, {"sequence_length", int64(length)}} {
		if err := o.rt.check(o.rt.addFreeDimOverride(options, dim.name, dim.value)); err != nil {
			return 0, err
		}
	}
	var pin runtime.Pinner
	pin.Pin(o.modelPathPtr)
	var session uintptr
	createErr := o.rt.check(o.rt.createSession(o.rt.env, o.modelPathPtr, options, &session))
	pin.Unpin()
	if createErr != nil {
		if session != 0 {
			o.rt.releaseSession(session)
		}
		return 0, fmt.Errorf("specialize %s batch=%d tokens=%d: %w", o.providerName, batch, length, createErr)
	}
	gpu, cpu, err := o.rt.assignmentCounts(session)
	if err != nil || gpu == 0 {
		o.rt.releaseSession(session)
		if err == nil {
			err = errors.New("text batch accepted no GPU nodes")
		}
		return 0, err
	}
	if batch == 1 && length == 128 {
		o.querySession = session
	} else {
		o.batchSessions[length] = session
	}
	if o.log != nil {
		_, _ = fmt.Fprintf(o.log, "kennembed: text batch=%d tokens=%d nodes GPU=%d CPU=%d\n", batch, length, gpu, cpu)
	}
	return session, nil
}

func (o *ort) textBatchTensor(ids [][]int, batch, length, kind int) (uintptr, error) {
	var value uintptr
	if err := o.rt.check(o.rt.createTensor(o.rt.allocator, []int64{int64(batch), int64(length)}, 2, 7, &value)); err != nil {
		return 0, err
	}
	var data unsafe.Pointer
	if err := o.rt.check(o.rt.tensorData(value, &data)); err != nil {
		o.rt.releaseValue(value)
		return 0, err
	}
	target := unsafe.Slice((*int64)(data), batch*length)
	clear(target)
	for row := range batch {
		// Duplicate a valid row for unused slots; an all-zero mask row can
		// produce NaNs in attention. Dummy rows are never pooled or returned.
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

func (o *ort) runTextBatch(ctx context.Context, ids [][]int, batch, length int) ([][]float32, error) {
	var output uintptr
	err := func() error {
		o.batchMu.Lock()
		defer o.batchMu.Unlock()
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
				o.rt.releaseValue(value)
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
		return o.rt.check(o.rt.run(session, 0, pointers[:3], values, 3, pointers[3:], 1, &output))
	}()
	if output != 0 {
		defer o.rt.releaseValue(output)
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var info, elements uintptr
	if err := o.rt.check(o.rt.tensorTypeAndShape(output, &info)); err != nil {
		return nil, err
	}
	defer o.rt.releaseTensorShapeInfo(info)
	if err := o.rt.check(o.rt.tensorShapeElementCount(info, &elements)); err != nil {
		return nil, err
	}
	if elements != uintptr(batch*length*768) {
		return nil, fmt.Errorf("invalid text batch output: got %d elements, want %d", elements, batch*length*768)
	}
	var data unsafe.Pointer
	if err := o.rt.check(o.rt.tensorData(output, &data)); err != nil {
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
