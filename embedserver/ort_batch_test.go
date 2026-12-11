package embedserver

import (
	"slices"
	"sync"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestORTTextBucket(t *testing.T) {
	for _, tc := range []struct {
		tokens, wantBatch, wantLen int
	}{
		{1, 32, 128},
		{128, 32, 128},
		{129, 16, 256},
		{256, 16, 256},
		{257, 8, 512},
		{512, 8, 512},
		{513, 4, 1024},
		{1024, 4, 1024},
		{1025, 2, 2048},
		{2048, 2, 2048},
	} {
		batch, length := ortTextBucket(tc.tokens)
		assert.Equal(t, tc.wantBatch, batch, "tokens=%d", tc.tokens)
		assert.Equal(t, tc.wantLen, length, "tokens=%d", tc.tokens)
		assert.LessOrEqual(t, batch*length, ortBatchTokens)
	}
}

func TestValidateORTTextBatch(t *testing.T) {
	require.Error(t, validateORTTextBatch(nil))
	require.Error(t, validateORTTextBatch([][]int{{}}))
	require.Error(t, validateORTTextBatch([][]int{make([]int, 2049)}))
	require.Error(t, validateORTTextBatch([][]int{make([]int, 2048), make([]int, 2048), {1}}))
	require.NoError(t, validateORTTextBatch([][]int{make([]int, 2048), make([]int, 2048)}))
}

type fakeORTTensor struct {
	batch, length int
	i64           []int64
	f32           []float32
}

type fakeORTRun struct {
	session       uintptr
	batch, length int
	inputIDs      []int64
	attentionMask []int64
	tokenTypeIDs  []int64
}

type fakeORTSessionSpec struct {
	handle        uintptr
	batch, length int64
}

type fakeORTRuntimeHarness struct {
	mu              sync.Mutex
	nextHandle      uintptr
	tensors         map[uintptr]*fakeORTTensor
	shapeInfos      map[uintptr]uintptr
	optionsDims     map[uintptr]map[string]int64
	sessions        map[uintptr]fakeORTSessionSpec
	createdSessions []fakeORTSessionSpec
	runs            []fakeORTRun
	releasedValues  int
	releasedShapes  int
	releasedOptions int
	epGraphs        []uintptr
	epName          []byte
	modelPathBytes  []byte
	rt              *ortRuntime
}

func newFakeORTRuntime(t *testing.T) (*fakeORTRuntimeHarness, *ort) {
	t.Helper()
	h := &fakeORTRuntimeHarness{
		nextHandle:     100,
		tensors:        make(map[uintptr]*fakeORTTensor),
		shapeInfos:     make(map[uintptr]uintptr),
		optionsDims:    make(map[uintptr]map[string]int64),
		sessions:       make(map[uintptr]fakeORTSessionSpec),
		epGraphs:       []uintptr{1},
		epName:         []byte(tensorRTRTXProvider + "\x00"),
		modelPathBytes: []byte("model.onnx\x00"),
	}
	alloc := func() uintptr {
		h.nextHandle++
		return h.nextHandle
	}

	querySessionHandle := alloc()
	h.sessions[querySessionHandle] = fakeORTSessionSpec{handle: querySessionHandle, batch: 1, length: 128}
	batchOptsHandle := alloc()
	h.optionsDims[batchOptsHandle] = map[string]int64{}

	rt := &ortRuntime{
		env:       1,
		allocator: 2,
		errorMessage: func(uintptr) string {
			return "fake error"
		},
		releaseStatus: func(uintptr) {},
		cloneOptions: func(_ uintptr, out *uintptr) uintptr {
			h.mu.Lock()
			defer h.mu.Unlock()
			id := alloc()
			h.optionsDims[id] = map[string]int64{}
			*out = id
			return 0
		},
		releaseOptions: func(id uintptr) {
			h.mu.Lock()
			defer h.mu.Unlock()
			delete(h.optionsDims, id)
			h.releasedOptions++
		},
		addFreeDimOverride: func(opts uintptr, name string, value int64) uintptr {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.optionsDims[opts][name] = value
			return 0
		},
		createSession: func(_ uintptr, _ unsafe.Pointer, opts uintptr, out *uintptr) uintptr {
			h.mu.Lock()
			defer h.mu.Unlock()
			dims := h.optionsDims[opts]
			id := alloc()
			spec := fakeORTSessionSpec{
				handle: id,
				batch:  dims["batch_size"],
				length: dims["sequence_length"],
			}
			h.sessions[id] = spec
			h.createdSessions = append(h.createdSessions, spec)
			*out = id
			return 0
		},
		releaseSession: func(id uintptr) {
			h.mu.Lock()
			defer h.mu.Unlock()
			delete(h.sessions, id)
		},
		sessionEpGraphAssignment: func(_ uintptr, graphs *unsafe.Pointer, count *uintptr) uintptr {
			*graphs = unsafe.Pointer(&h.epGraphs[0])
			*count = uintptr(len(h.epGraphs))
			return 0
		},
		epSubgraphEpName: func(_ uintptr, name **byte) uintptr {
			*name = &h.epName[0]
			return 0
		},
		epSubgraphNodes: func(_ uintptr, _ *unsafe.Pointer, count *uintptr) uintptr {
			*count = 16
			return 0
		},
		createTensor: func(_ uintptr, shape []int64, _ uintptr, _ int32, out *uintptr) uintptr {
			h.mu.Lock()
			defer h.mu.Unlock()
			batch, length := int(shape[0]), int(shape[1])
			id := alloc()
			h.tensors[id] = &fakeORTTensor{
				batch:  batch,
				length: length,
				i64:    make([]int64, batch*length),
			}
			*out = id
			return 0
		},
		tensorData: func(id uintptr, data *unsafe.Pointer) uintptr {
			h.mu.Lock()
			defer h.mu.Unlock()
			tensor := h.tensors[id]
			if tensor.f32 != nil {
				*data = unsafe.Pointer(&tensor.f32[0])
			} else {
				*data = unsafe.Pointer(&tensor.i64[0])
			}
			return 0
		},
		releaseValue: func(id uintptr) {
			h.mu.Lock()
			defer h.mu.Unlock()
			delete(h.tensors, id)
			h.releasedValues++
		},
		run: func(session uintptr, _ uintptr, _ []*byte, values []uintptr, _ uintptr, _ []*byte, _ uintptr, out *uintptr) uintptr {
			h.mu.Lock()
			defer h.mu.Unlock()
			idsT := h.tensors[values[0]]
			maskT := h.tensors[values[1]]
			typeT := h.tensors[values[2]]
			batch, length := idsT.batch, idsT.length
			h.runs = append(h.runs, fakeORTRun{
				session:       session,
				batch:         batch,
				length:        length,
				inputIDs:      slices.Clone(idsT.i64),
				attentionMask: slices.Clone(maskT.i64),
				tokenTypeIDs:  slices.Clone(typeT.i64),
			})
			hidden := make([]float32, batch*length*768)
			for row := range batch {
				for col := range length {
					mask := maskT.i64[row*length+col]
					tok := idsT.i64[row*length+col]
					base := (row*length + col) * 768
					if mask == 0 {
						// Poison padded slots so pooling that includes padding fails immediately.
						for j := range 768 {
							hidden[base+j] = 1e6
						}
						continue
					}
					for j := range 768 {
						hidden[base+j] = float32(tok) + float32(j)*0.01
					}
				}
			}
			outID := alloc()
			h.tensors[outID] = &fakeORTTensor{
				batch:  batch,
				length: length,
				f32:    hidden,
			}
			*out = outID
			return 0
		},
		tensorTypeAndShape: func(id uintptr, info *uintptr) uintptr {
			h.mu.Lock()
			defer h.mu.Unlock()
			tensor := h.tensors[id]
			infoID := alloc()
			h.shapeInfos[infoID] = uintptr(len(tensor.f32))
			*info = infoID
			return 0
		},
		tensorShapeElementCount: func(info uintptr, count *uintptr) uintptr {
			h.mu.Lock()
			defer h.mu.Unlock()
			*count = h.shapeInfos[info]
			return 0
		},
		releaseTensorShapeInfo: func(info uintptr) {
			h.mu.Lock()
			defer h.mu.Unlock()
			delete(h.shapeInfos, info)
			h.releasedShapes++
		},
	}
	h.rt = rt
	o := &ort{
		rt:            rt,
		providerName:  tensorRTRTXProvider,
		batched:       true,
		batchOpts:     batchOptsHandle,
		modelPathPtr:  unsafe.Pointer(&h.modelPathBytes[0]),
		modelPathHold: h.modelPathBytes,
		querySession:  querySessionHandle,
		batchSessions: make(map[int]uintptr),
	}
	return h, o
}

func expectedMeanPooled(tokens []int) []float32 {
	out := make([]float32, 768)
	for _, tok := range tokens {
		for j := range 768 {
			out[j] += (float32(tok) + float32(j)*0.01) / float32(len(tokens))
		}
	}
	return out
}

func makeTokenSeq(length, start int) []int {
	seq := make([]int, length)
	for i := range seq {
		seq[i] = start + i
	}
	return seq
}

func TestORTInferBatchOrderingPaddingMasksPoolingAndRelease(t *testing.T) {
	h, o := newFakeORTRuntime(t)

	// Mix lengths across 256, 128, and 512 buckets in non-sorted order.
	in0 := makeTokenSeq(200, 10)  // bucket (16, 256)
	in1 := []int{3, 7, 11}        // bucket (32, 128)
	in2 := makeTokenSeq(300, 500) // bucket (8, 512)
	in3 := []int{21, 29, 31, 37}  // bucket (32, 128)
	inputs := [][]int{in0, in1, in2, in3}

	vectors, err := o.inferBatch(t.Context(), inputs)
	require.NoError(t, err)
	require.Len(t, vectors, len(inputs))

	// Original input order must be preserved and mean pooling must exclude padded slots.
	for i, seq := range inputs {
		assert.InDeltaSlice(t, expectedMeanPooled(seq), vectors[i], 1e-3, "input %d", i)
	}

	// Expect 3 native runs: length 128 (2 real rows, batch 32), 256 (1 real row, batch 16), 512 (1 real row, batch 8).
	require.Len(t, h.runs, 3)

	// Verify bucket 128 run: 2 real rows + 30 dummy rows duplicating the last real row (in3).
	r128 := h.runs[0]
	assert.Equal(t, 32, r128.batch)
	assert.Equal(t, 128, r128.length)
	for col := range 128 {
		if col < len(in1) {
			assert.Equal(t, int64(in1[col]), r128.inputIDs[col])
			assert.Equal(t, int64(1), r128.attentionMask[col])
		} else {
			assert.Zero(t, r128.inputIDs[col])
			assert.Zero(t, r128.attentionMask[col])
		}
		assert.Zero(t, r128.tokenTypeIDs[col])
	}
	for row := 1; row < 32; row++ {
		// Row 1 is real (in3); rows 2..31 are dummy rows duplicating in3 with non-empty attention masks.
		for col := range 128 {
			offset := row*128 + col
			if col < len(in3) {
				assert.Equal(t, int64(in3[col]), r128.inputIDs[offset])
				assert.Equal(t, int64(1), r128.attentionMask[offset])
			} else {
				assert.Zero(t, r128.inputIDs[offset])
				assert.Zero(t, r128.attentionMask[offset])
			}
			assert.Zero(t, r128.tokenTypeIDs[offset])
		}
	}

	// Verify bucket 256 and 512 runs also populate non-empty masks on dummy rows.
	assert.Equal(t, 16, h.runs[1].batch)
	assert.Equal(t, 256, h.runs[1].length)
	assert.Equal(t, int64(1), h.runs[1].attentionMask[15*256])
	assert.Zero(t, h.runs[1].attentionMask[15*256+len(in0)])

	assert.Equal(t, 8, h.runs[2].batch)
	assert.Equal(t, 512, h.runs[2].length)
	assert.Equal(t, int64(1), h.runs[2].attentionMask[7*512])
	assert.Zero(t, h.runs[2].attentionMask[7*512+len(in2)])

	// Every input tensor (3 per run), output tensor (1 per run), shape info, and cloned options must be released.
	assert.Empty(t, h.tensors, "all input and output tensors must be released")
	assert.Empty(t, h.shapeInfos, "all tensor shape infos must be released")
	assert.Equal(t, 3*4, h.releasedValues)
	assert.Equal(t, 3, h.releasedShapes)
	assert.Equal(t, 3, h.releasedOptions)
}

func TestORTInferBatchReusesQuerySession(t *testing.T) {
	h, o := newFakeORTRuntime(t)
	querySession := o.querySession

	first := []int{5, 9, 13}
	second := []int{42, 43}

	v1, err := o.inferBatch(t.Context(), [][]int{first})
	require.NoError(t, err)
	assert.InDeltaSlice(t, expectedMeanPooled(first), v1[0], 1e-3)

	v2, err := o.inferBatch(t.Context(), [][]int{second})
	require.NoError(t, err)
	assert.InDeltaSlice(t, expectedMeanPooled(second), v2[0], 1e-3)

	assert.Empty(t, h.createdSessions, "lone short queries must reuse the pre-built query session")
	require.Len(t, h.runs, 2)
	for _, r := range h.runs {
		assert.Equal(t, querySession, r.session)
		assert.Equal(t, 1, r.batch)
		assert.Equal(t, 128, r.length)
	}
	assert.Empty(t, h.tensors)
	assert.Empty(t, h.shapeInfos)
}

func TestORTInferBatchSplitsAcrossBucketRowLimit(t *testing.T) {
	h, o := newFakeORTRuntime(t)

	// Three 1025-token inputs (total 3075 <= 4096) all fall into the (batch=2, len=2048) bucket,
	// forcing two split native calls and reusing one specialized (2, 2048) session.
	in0 := makeTokenSeq(1025, 1)
	in1 := makeTokenSeq(1025, 2000)
	in2 := makeTokenSeq(1025, 4000)
	// Interleave a short input to verify original order across both buckets and split calls.
	short := []int{77, 88, 99}
	inputs := [][]int{in0, short, in1, in2}

	vectors, err := o.inferBatch(t.Context(), inputs)
	require.NoError(t, err)
	require.Len(t, vectors, 4)
	for i, seq := range inputs {
		assert.InDeltaSlice(t, expectedMeanPooled(seq), vectors[i], 1e-2, "input %d", i)
	}

	// Only one new session should be created for (batch=2, length=2048); the lone short input uses querySession.
	require.Len(t, h.createdSessions, 1)
	assert.Equal(t, int64(2), h.createdSessions[0].batch)
	assert.Equal(t, int64(2048), h.createdSessions[0].length)

	// Runs: 1 for bucket 128 (querySession), then 2 split calls for bucket 2048 on the same specialized session.
	require.Len(t, h.runs, 3)
	assert.Equal(t, o.querySession, h.runs[0].session)
	assert.Equal(t, h.createdSessions[0].handle, h.runs[1].session)
	assert.Equal(t, h.createdSessions[0].handle, h.runs[2].session)

	// First 2048 split carries in0 (row 0) and in1 (row 1).
	assert.Equal(t, int64(in0[0]), h.runs[1].inputIDs[0])
	assert.Equal(t, int64(in1[0]), h.runs[1].inputIDs[2048])
	// Second 2048 split carries in2 (row 0) and duplicates in2 as a dummy row (row 1) with non-empty mask.
	assert.Equal(t, int64(in2[0]), h.runs[2].inputIDs[0])
	assert.Equal(t, int64(in2[0]), h.runs[2].inputIDs[2048])
	assert.Equal(t, int64(1), h.runs[2].attentionMask[2048])
	assert.Zero(t, h.runs[2].attentionMask[2048+len(in2)])

	assert.Empty(t, h.tensors)
	assert.Empty(t, h.shapeInfos)
	assert.Equal(t, 3*4, h.releasedValues)
}
