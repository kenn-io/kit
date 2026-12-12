//go:build linux || (darwin && arm64) || windows

package embedserver

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedtest"
)

func TestLlamaABIAssumptions(t *testing.T) {
	assert.Equal(t, uintptr(llamaModelParamsSize), unsafe.Sizeof(llamaModelParams{}))
	assert.Equal(t, uintptr(llamaContextParamsSize), unsafe.Sizeof(llamaContextParams{}))

	var b llamaBatch
	assert.Equal(t, uintptr(56), unsafe.Sizeof(b))
	assert.Equal(t, uintptr(0), unsafe.Offsetof(b.tokenCount))
	assert.Equal(t, uintptr(8), unsafe.Offsetof(b.token))
	assert.Equal(t, uintptr(24), unsafe.Offsetof(b.position))
	assert.Equal(t, uintptr(32), unsafe.Offsetof(b.seqCount))
	assert.Equal(t, uintptr(40), unsafe.Offsetof(b.seqID))
	assert.Equal(t, uintptr(48), unsafe.Offsetof(b.outputs))

	var o llamaTensorOverride
	assert.Equal(t, uintptr(16), unsafe.Sizeof(o))
	assert.Equal(t, uintptr(0), unsafe.Offsetof(o.pattern))
	assert.Equal(t, uintptr(8), unsafe.Offsetof(o.buffer))

	// Sanity-check field offset constants stay aligned and within their structs.
	for _, field := range []struct {
		name               string
		offset, size, maxS uintptr
	}{
		{"modelDevices", modelDevices, 8, llamaModelParamsSize},
		{"modelTensorOverrides", modelTensorOverrides, 8, llamaModelParamsSize},
		{"modelNGPULayers", modelNGPULayers, 4, llamaModelParamsSize},
		{"contextNCtx", contextNCtx, 4, llamaContextParamsSize},
		{"contextNBatch", contextNBatch, 4, llamaContextParamsSize},
		{"contextNUBatch", contextNUBatch, 4, llamaContextParamsSize},
		{"contextNSeqMax", contextNSeqMax, 4, llamaContextParamsSize},
		{"contextNThreads", contextNThreads, 4, llamaContextParamsSize},
		{"contextNThreadsBatch", contextNThreadsBatch, 4, llamaContextParamsSize},
		{"contextPoolingType", contextPoolingType, 4, llamaContextParamsSize},
		{"contextEmbeddings", contextEmbeddings, 1, llamaContextParamsSize},
		{"contextOffloadKQV", contextOffloadKQV, 1, llamaContextParamsSize},
		{"contextKVUnified", contextKVUnified, 1, llamaContextParamsSize},
	} {
		assert.Zero(t, field.offset%field.size, "%s alignment", field.name)
		assert.LessOrEqual(t, field.offset+field.size, field.maxS, "%s bounds", field.name)
	}
}

func TestLlamaContextPrepareBatch(t *testing.T) {
	c := newLlamaContext(0, 16)
	defer c.pinner.Unpin()
	batch := c.prepareBatch([][]int{{101, 200, 102}, {101, 300}})
	require.Equal(t, int32(5), batch.tokenCount)
	assert.Equal(t, []int32{101, 200, 102, 101, 300}, unsafe.Slice(batch.token, 5))
	assert.Equal(t, []int32{0, 1, 2, 0, 1}, unsafe.Slice(batch.position, 5))
	assert.Equal(t, []int32{1, 1, 1, 1, 1}, unsafe.Slice(batch.seqCount, 5))
	assert.Equal(t, []int8{1, 1, 1, 1, 1}, unsafe.Slice(batch.outputs, 5))
	seqPtrs := unsafe.Slice(batch.seqID, 5)
	seqIDs := make([]int32, 5)
	for i, ptr := range seqPtrs {
		require.NotNil(t, ptr)
		seqIDs[i] = *ptr
	}
	assert.Equal(t, []int32{0, 0, 0, 1, 1}, seqIDs)
}

func BenchmarkLlamaContextPrepareBatch(b *testing.B) {
	for _, tc := range []struct {
		name      string
		seqs, len int
	}{
		{"32x32", 32, 32},
		{"64x16", 64, 16},
		{"1x1024", 1, 1024},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ids := inputs(1, tc.seqs, tc.len)
			c := newLlamaContext(0, 2048)
			defer c.pinner.Unpin()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				batch := c.prepareBatch(ids)
				if batch.tokenCount == 0 {
					require.Fail(b, "empty batch")
				}
			}
		})
	}
}

func TestSelectLlamaGPU(t *testing.T) {
	type dev struct {
		handle  uintptr
		kind    int32
		backend string
	}
	for _, tc := range []struct {
		name    string
		devices []dev
		backend string
		want    uintptr
	}{
		{name: "no devices"},
		{name: "cpu and accelerator only", devices: []dev{{1, 0, "CPU"}, {2, 3, "ACCEL"}}},
		{name: "nil handle ignored", devices: []dev{{0, ggmlDeviceGPU, "Vulkan"}, {2, ggmlDeviceIGPU, "Vulkan"}}, want: 2},
		{name: "first integrated gpu", devices: []dev{{1, 0, "CPU"}, {2, ggmlDeviceIGPU, "Vulkan"}, {3, ggmlDeviceIGPU, "Vulkan"}}, want: 2},
		{name: "discrete preferred over earlier integrated", devices: []dev{{1, ggmlDeviceIGPU, "Vulkan"}, {2, ggmlDeviceGPU, "Vulkan"}}, want: 2},
		{name: "first discrete gpu", devices: []dev{{1, ggmlDeviceGPU, "Vulkan"}, {2, ggmlDeviceGPU, "Vulkan"}, {3, ggmlDeviceIGPU, "Vulkan"}}, want: 1},
		{name: "filters by backend name CUDA vs Vulkan", devices: []dev{{1, ggmlDeviceGPU, "Vulkan"}, {2, ggmlDeviceGPU, "CUDA"}}, backend: "CUDA", want: 2},
		{name: "returns zero when requested backend absent", devices: []dev{{1, ggmlDeviceGPU, "Vulkan"}}, backend: "CUDA", want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			byHandle := make(map[uintptr]dev, len(tc.devices))
			for _, d := range tc.devices {
				if d.handle != 0 {
					byHandle[d.handle] = d
				}
			}
			var allow func(uintptr) bool
			if tc.backend != "" {
				allow = func(h uintptr) bool { return byHandle[h].backend == tc.backend }
			}
			got := selectLlamaGPU(
				uintptr(len(tc.devices)),
				func(i uintptr) uintptr { return tc.devices[i].handle },
				func(h uintptr) int32 { return byHandle[h].kind },
				allow,
			)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestLlamaAPISelectGPU(t *testing.T) {
	type fakeDev struct {
		handle uintptr
		kind   int32
		reg    uintptr
		desc   string
		buffer uintptr
	}
	const (
		regCPU    uintptr = 0x10
		regVulkan uintptr = 0x20
		regCUDA   uintptr = 0x30
		regMetal  uintptr = 0x40
	)
	regNames := map[uintptr]string{
		regCPU:    "CPU",
		regVulkan: "Vulkan",
		regCUDA:   "CUDA",
		regMetal:  "  MTL  ",
	}
	makeAPI := func(devices []fakeDev) *llamaAPI {
		byHandle := make(map[uintptr]fakeDev, len(devices))
		for _, d := range devices {
			if d.handle != 0 {
				byHandle[d.handle] = d
			}
		}
		return &llamaAPI{
			deviceCount:    func() uintptr { return uintptr(len(devices)) },
			device:         func(i uintptr) uintptr { return devices[i].handle },
			deviceType:     func(h uintptr) int32 { return byHandle[h].kind },
			deviceDescribe: func(h uintptr) string { return byHandle[h].desc },
			deviceBuffer:   func(h uintptr) uintptr { return byHandle[h].buffer },
			deviceReg:      func(h uintptr) uintptr { return byHandle[h].reg },
			regName:        func(r uintptr) string { return regNames[r] },
		}
	}

	multi := makeAPI([]fakeDev{
		{handle: 1, kind: 0, reg: regCPU, desc: "CPU", buffer: 0x001},
		{handle: 2, kind: ggmlDeviceGPU, reg: 0, desc: "Unregistered GPU", buffer: 0x002},
		{handle: 3, kind: ggmlDeviceIGPU, reg: regVulkan, desc: "Integrated Vulkan GPU", buffer: 0x101},
		{handle: 4, kind: ggmlDeviceGPU, reg: regVulkan, desc: "  Discrete Vulkan GPU  ", buffer: 0x102},
		{handle: 5, kind: ggmlDeviceGPU, reg: regCUDA, desc: "NVIDIA B300", buffer: 0x201},
		{handle: 6, kind: ggmlDeviceGPU, reg: regCUDA, desc: "NVIDIA A100", buffer: 0x202},
		{handle: 7, kind: ggmlDeviceGPU, reg: regMetal, desc: "Apple M4 Max", buffer: 0x301},
	})

	t.Run("isolates CUDA, Vulkan, and Metal by registration name", func(t *testing.T) {
		cudaDev, err := multi.selectGPU(llamaCUDABackend, llamaCUDABackend)
		require.NoError(t, err)
		assert.Equal(t, llamaDevice{
			handle:  5,
			name:    "NVIDIA B300",
			backend: llamaCUDABackend,
			buffer:  0x201,
		}, cudaDev)

		vulkanDev, err := multi.selectGPU("Vulkan", "Vulkan")
		require.NoError(t, err)
		assert.Equal(t, llamaDevice{
			handle:  4,
			name:    "Discrete Vulkan GPU",
			backend: "Vulkan",
			buffer:  0x102,
		}, vulkanDev)

		metalDev, err := multi.selectGPU("MTL", "Metal")
		require.NoError(t, err)
		assert.Equal(t, llamaDevice{
			handle:  7,
			name:    "Apple M4 Max",
			backend: "Metal",
			buffer:  0x301,
		}, metalDev)
	})

	t.Run("defaults empty regName and backend to platform backend", func(t *testing.T) {
		dev, err := multi.selectGPU("", "")
		require.NoError(t, err)
		assert.Equal(t, llamaBackend, dev.backend)
		if llamaRegName == "MTL" {
			assert.Equal(t, uintptr(7), dev.handle)
			assert.Equal(t, uintptr(0x301), dev.buffer)
		} else {
			assert.Equal(t, uintptr(4), dev.handle)
			assert.Equal(t, uintptr(0x102), dev.buffer)
		}
	})

	t.Run("missing backend returns errLlamaUnavailable", func(t *testing.T) {
		vulkanOnly := makeAPI([]fakeDev{
			{handle: 1, kind: 0, reg: regCPU, desc: "CPU"},
			{handle: 4, kind: ggmlDeviceGPU, reg: regVulkan, desc: "Discrete Vulkan GPU", buffer: 0x102},
		})
		_, err := vulkanOnly.selectGPU(llamaCUDABackend, llamaCUDABackend)
		require.ErrorIs(t, err, errLlamaUnavailable)
		require.ErrorContains(t, err, "ggml found no CUDA GPU")

		_, err = vulkanOnly.selectGPU("MTL", "Metal")
		require.ErrorIs(t, err, errLlamaUnavailable)
		require.ErrorContains(t, err, "ggml found no Metal GPU")
	})

	t.Run("blank description falls back to backend name", func(t *testing.T) {
		api := makeAPI([]fakeDev{
			{handle: 9, kind: ggmlDeviceGPU, reg: regCUDA, desc: "   ", buffer: 0x209},
		})
		dev, err := api.selectGPU(llamaCUDABackend, llamaCUDABackend)
		require.NoError(t, err)
		assert.Equal(t, llamaDevice{
			handle:  9,
			name:    llamaCUDABackend,
			backend: llamaCUDABackend,
			buffer:  0x209,
		}, dev)
	})
}

func fakeLlamaAPI() (*llamaAPI, llamaDevice) {
	var nextCtx uintptr = 100
	api := &llamaAPI{
		loadedBackends:  make(map[string]bool),
		modelDefaults:   func() llamaModelParams { return llamaModelParams{} },
		contextDefaults: func() llamaContextParams { return llamaContextParams{} },
		loadModel:       func(string, llamaModelParams) uintptr { return 42 },
		initContext: func(uintptr, llamaContextParams) uintptr {
			nextCtx++
			return nextCtx
		},
		modelVocab:  func(uintptr) uintptr { return 77 },
		ctxTrain:    func(uintptr) int32 { return 2048 },
		outputWidth: func(uintptr) int32 { return 3 },
		modelMeta:   func(uintptr, string, *byte, uintptr) int32 { return -1 },
		hasEncoder:  func(uintptr) bool { return true },
		hasDecoder:  func(uintptr) bool { return false },
		poolingType: func(uintptr) int32 { return llamaPoolingMean },
		getMemory:   func(uintptr) uintptr { return 0x88 },
		memoryClear: func(uintptr, bool) {},
		freeContext: func(uintptr) {},
		freeModel:   func(uintptr) {},
		encode:      func(uintptr, llamaBatch) int32 { return 0 },
		decode:      func(uintptr, llamaBatch) int32 { return 0 },
		vocabBOS:    func(uintptr) int32 { return 101 },
		vocabEOS:    func(uintptr) int32 { return 102 },
		vocabSEP:    func(uintptr) int32 { return 102 },
		tokenize: func(_ uintptr, _ *byte, textLen int32, out *int32, maxOut int32, _ bool, _ bool) int32 {
			n := max(textLen, 1)
			if maxOut < n {
				return -n
			}
			slice := unsafe.Slice(out, n)
			for i := range slice {
				slice[i] = int32(100 + i)
			}
			return n
		},
	}
	dev := llamaDevice{handle: 0xcafe, name: "Fake GPU", backend: llamaBackend, buffer: 0xbeef}
	return api, dev
}

func TestLlamaTextLifecycleAndErrors(t *testing.T) {
	t.Run("no gpu reports unavailable", func(t *testing.T) {
		api, dev := fakeLlamaAPI()
		dev.name = ""
		api.loadModel = func(string, llamaModelParams) uintptr {
			require.Fail(t, "loadModel must not run without a GPU")
			return 0
		}
		_, err := newLlamaText(api, dev, "model.gguf", 0)
		require.ErrorIs(t, err, errLlamaUnavailable)
		require.ErrorContains(t, err, "ggml found no "+llamaBackend+" GPU")
	})

	t.Run("loadModel failure formats log and skips free", func(t *testing.T) {
		api, dev := fakeLlamaAPI()
		api.loadModel = func(string, llamaModelParams) uintptr { return 0 }
		api.freeModel = func(uintptr) { assert.Fail(t, "freeModel must not run on null handle") }
		_, err := newLlamaText(api, dev, "/tmp/model.gguf", 0)
		require.EqualError(t, err, "llama.cpp could not load model.gguf")

		api.logTail = []string{"out of VRAM"}
		_, err = newLlamaText(api, dev, "/tmp/model.gguf", 0)
		require.EqualError(t, err, "llama.cpp could not load model.gguf: out of VRAM")
	})

	t.Run("initContext failure frees prior contexts and model", func(t *testing.T) {
		api, dev := fakeLlamaAPI()
		var freedContexts []uintptr
		var freedModels []uintptr
		calls := 0
		api.initContext = func(uintptr, llamaContextParams) uintptr {
			calls++
			if calls == 2 {
				return 0
			}
			return uintptr(calls)
		}
		api.freeContext = func(h uintptr) { freedContexts = append(freedContexts, h) }
		api.freeModel = func(h uintptr) { freedModels = append(freedModels, h) }

		_, err := newLlamaText(api, dev, "model.gguf", 0)
		require.ErrorContains(t, err, "llama.cpp could not create a context")
		assert.Equal(t, []uintptr{1}, freedContexts)
		assert.Equal(t, []uintptr{42}, freedModels)
	})

	t.Run("invalid embedding size fails and frees model", func(t *testing.T) {
		for _, size := range []int32{0, -1} {
			api, dev := fakeLlamaAPI()
			var freedModels int
			api.outputWidth = func(uintptr) int32 { return size }
			api.freeModel = func(uintptr) { freedModels++ }
			_, err := newLlamaText(api, dev, "model.gguf", 0)
			require.ErrorContains(t, err, "invalid embedding size")
			assert.Equal(t, 1, freedModels)
		}
	})

	t.Run("device handle and gpuBuffer populate model params only when non-zero", func(t *testing.T) {
		for _, tc := range []struct {
			handle, buf uintptr
		}{
			{0, 0},
			{0xcafe, 0xbeef},
		} {
			api, dev := fakeLlamaAPI()
			dev.handle, dev.buffer = tc.handle, tc.buf
			var gotDevices *uintptr
			var gotOverride *llamaTensorOverride
			api.loadModel = func(_ string, p llamaModelParams) uintptr {
				gotDevices = *(**uintptr)(unsafe.Add(unsafe.Pointer(&p.raw), modelDevices))
				if tc.handle != 0 {
					require.NotNil(t, gotDevices)
					pair := unsafe.Slice(gotDevices, 2)
					assert.Equal(t, tc.handle, pair[0])
					assert.Zero(t, pair[1])
				}
				gotOverride = *(**llamaTensorOverride)(unsafe.Add(unsafe.Pointer(&p.raw), modelTensorOverrides))
				if tc.buf != 0 {
					require.NotNil(t, gotOverride)
					pair := unsafe.Slice(gotOverride, 2)
					assert.Equal(t, &llamaInputTables[0], pair[0].pattern)
					assert.Equal(t, tc.buf, pair[0].buffer)
					assert.Nil(t, pair[1].pattern)
					assert.Zero(t, pair[1].buffer)
				}
				return 42
			}
			text, err := newLlamaText(api, dev, "model.gguf", 0)
			require.NoError(t, err)
			require.NoError(t, text.Close())
			if tc.handle == 0 {
				assert.Nil(t, gotDevices)
			}
			if tc.buf == 0 {
				assert.Nil(t, gotOverride)
			}
		}
	})

	t.Run("CUDA backend placement and batch token budget", func(t *testing.T) {
		api, dev := fakeLlamaAPI()
		dev.name = "NVIDIA A100"
		dev.backend = llamaCUDABackend
		text, err := newLlamaText(api, dev, "model.gguf", 0)
		require.NoError(t, err)
		defer func() { require.NoError(t, text.Close()) }()
		assert.Equal(t, "GPU NVIDIA A100 (llama.cpp CUDA)", text.placement())
		assert.Equal(t, llamaCUDABatchTokens, text.batchTokens())
		assert.False(t, text.isCPU())
	})

	t.Run("CPU backend placement, zero GPU layers, and single context", func(t *testing.T) {
		api, _ := fakeLlamaAPI()
		var gotNGPULayers int32 = -99
		gotOffloadKQV := true
		var ctxCalls int
		api.loadModel = func(_ string, p llamaModelParams) uintptr {
			gotNGPULayers = *(*int32)(unsafe.Add(unsafe.Pointer(&p.raw), modelNGPULayers))
			return 42
		}
		api.initContext = func(_ uintptr, p llamaContextParams) uintptr {
			ctxCalls++
			gotOffloadKQV = p.getBool(contextOffloadKQV)
			return uintptr(100 + ctxCalls)
		}
		dev := llamaDevice{handle: 0x1, name: "CPU", backend: "CPU", isCPU: true, reason: errors.New("no GPU")}
		text, err := newLlamaText(api, dev, "model.gguf", 0)
		require.NoError(t, err)
		defer func() { require.NoError(t, text.Close()) }()
		assert.True(t, text.isCPU())
		assert.Equal(t, 0, text.batchTokens())
		assert.Equal(t, int32(0), gotNGPULayers)
		assert.False(t, gotOffloadKQV)
		assert.Equal(t, 1, ctxCalls)
		assert.Equal(t, "CPU (llama.cpp) because no GPU could run it: no GPU", text.placement())
	})

	t.Run("loadBackendLibrary is idempotent and reports failure", func(t *testing.T) {
		packLib := filepath.Join(t.TempDir(), "libggml-cuda.so")
		api, _ := fakeLlamaAPI()
		var loads int
		api.loadBackend = func(string) uintptr {
			loads++
			return 0x1234
		}
		require.NoError(t, api.loadBackendLibrary(packLib))
		require.NoError(t, api.loadBackendLibrary(packLib))
		assert.Equal(t, 1, loads)

		apiFail, _ := fakeLlamaAPI()
		apiFail.loadBackend = func(string) uintptr { return 0 }
		apiFail.logTail = []string{"libcuda.so.1: cannot open shared object file"}
		err := apiFail.loadBackendLibrary(packLib)
		require.ErrorIs(t, err, errLlamaUnavailable)
		require.ErrorContains(t, err, "libggml-cuda.so")
		require.ErrorContains(t, err, "libcuda.so.1")
	})

	t.Run("inferBatch validation, errors, cloning, and idempotent Close", func(t *testing.T) {
		api, dev := fakeLlamaAPI()
		var freedContexts, freedModels int
		api.freeContext = func(uintptr) { freedContexts++ }
		api.freeModel = func(uintptr) { freedModels++ }
		vectors := [2][3]float32{{1, 2, 3}, {4, 5, 6}}
		api.sequenceEmbed = func(_ uintptr, seq int32) unsafe.Pointer {
			return unsafe.Pointer(&vectors[seq][0])
		}

		text, err := newLlamaText(api, dev, "model.gguf", 0)
		require.NoError(t, err)
		assert.Equal(t, "GPU Fake GPU (llama.cpp "+llamaBackend+")", text.placement())
		assert.False(t, text.isCPU())
		assert.Equal(t, 3, text.dimensions())

		_, err = text.inferBatch(t.Context(), nil)
		require.ErrorContains(t, err, "1 to")
		_, err = text.inferBatch(t.Context(), make([][]int, maxBatchInputs+1))
		require.ErrorContains(t, err, "1 to")
		_, err = text.inferBatch(t.Context(), [][]int{{}})
		require.ErrorContains(t, err, "empty input")
		_, err = text.inferBatch(t.Context(), [][]int{make([]int, text.maxTokens+1)})
		require.ErrorContains(t, err, "at most 2048 tokens")

		got, err := text.inferBatch(t.Context(), [][]int{{101, 102}, {101, 200}})
		require.NoError(t, err)
		assert.Equal(t, [][]float32{{1, 2, 3}, {4, 5, 6}}, got)
		// Mutating returned vectors must not affect the native buffer.
		got[0][0] = 99
		assert.InDelta(t, float32(1), vectors[0][0], 0)

		// Encode failure propagates status and log.
		api.encode = func(uintptr, llamaBatch) int32 { return -2 }
		api.logTail = []string{"vk error"}
		_, err = text.infer(t.Context(), []int{101})
		require.EqualError(t, err, "llama.cpp inference failed with status -2: vk error")

		// Nil embedding pointer fails with the input index.
		api.encode = func(uintptr, llamaBatch) int32 { return 0 }
		api.sequenceEmbed = func(uintptr, int32) unsafe.Pointer { return nil }
		_, err = text.inferBatch(t.Context(), [][]int{{101}})
		require.ErrorContains(t, err, "no embedding for input 0")

		require.NoError(t, text.Close())
		require.NoError(t, text.Close())
		assert.Equal(t, llamaContexts, freedContexts)
		assert.Equal(t, 1, freedModels)
	})
}

func TestLlamaPoolingFromGGUF(t *testing.T) {
	t.Run("passes LLAMA_POOLING_TYPE_UNSPECIFIED and accepts MEAN, CLS, LAST", func(t *testing.T) {
		for _, pt := range []int32{llamaPoolingMean, llamaPoolingCLS, llamaPoolingLast} {
			api, dev := fakeLlamaAPI()
			var gotPoolingParam int32 = 99
			var gotKVUnified bool
			api.initContext = func(_ uintptr, p llamaContextParams) uintptr {
				gotPoolingParam = p.getInt32(contextPoolingType)
				gotKVUnified = p.getBool(contextKVUnified)
				return 101
			}
			api.poolingType = func(uintptr) int32 { return pt }
			text, err := newLlamaText(api, dev, "model.gguf", 0)
			require.NoError(t, err)
			assert.Equal(t, int32(llamaPoolingUnspecified), gotPoolingParam)
			assert.True(t, gotKVUnified)
			assert.Equal(t, pt, text.pooling)
			require.NoError(t, text.Close())
		}
	})

	t.Run("rejects NONE, RANK, and UNSPECIFIED pooling with not an embedding model", func(t *testing.T) {
		for _, pt := range []int32{llamaPoolingNone, llamaPoolingRank, llamaPoolingUnspecified} {
			api, dev := fakeLlamaAPI()
			var freedCtx, freedModel int
			api.poolingType = func(uintptr) int32 { return pt }
			api.freeContext = func(uintptr) { freedCtx++ }
			api.freeModel = func(uintptr) { freedModel++ }
			_, err := newLlamaText(api, dev, "chat.gguf", 0)
			require.ErrorIs(t, err, errNotEmbeddingModel)
			require.ErrorContains(t, err, "not an embedding model")
			assert.Equal(t, 1, freedCtx)
			assert.Equal(t, 1, freedModel)
		}
	})
}

func TestLlamaEncodeDecodeAndMemoryClear(t *testing.T) {
	t.Run("encoder-only calls encode and clears memory before each batch", func(t *testing.T) {
		api, dev := fakeLlamaAPI()
		api.hasEncoder = func(uintptr) bool { return true }
		api.hasDecoder = func(uintptr) bool { return false }
		var events []string
		api.getMemory = func(h uintptr) uintptr { return h + 1000 }
		api.memoryClear = func(mem uintptr, data bool) {
			assert.True(t, data)
			assert.NotZero(t, mem)
			events = append(events, "clear")
		}
		api.encode = func(uintptr, llamaBatch) int32 {
			events = append(events, "encode")
			return 0
		}
		api.decode = func(uintptr, llamaBatch) int32 {
			assert.Fail(t, "encoder-only model must not call decode")
			return 0
		}
		vec := [3]float32{1, 0, 0}
		api.sequenceEmbed = func(uintptr, int32) unsafe.Pointer { return unsafe.Pointer(&vec[0]) }

		text, err := newLlamaText(api, dev, "bert.gguf", 0)
		require.NoError(t, err)
		defer func() { require.NoError(t, text.Close()) }()
		_, err = text.infer(t.Context(), []int{101, 200, 102})
		require.NoError(t, err)
		_, err = text.infer(t.Context(), []int{101, 300, 102})
		require.NoError(t, err)
		assert.Equal(t, []string{"clear", "encode", "clear", "encode"}, events)
	})

	t.Run("decoder-only calls decode and clears memory before each batch", func(t *testing.T) {
		api, dev := fakeLlamaAPI()
		api.hasEncoder = func(uintptr) bool { return false }
		api.hasDecoder = func(uintptr) bool { return true }
		api.poolingType = func(uintptr) int32 { return llamaPoolingLast }
		var events []string
		api.getMemory = func(h uintptr) uintptr { return h + 2000 }
		api.memoryClear = func(mem uintptr, data bool) {
			assert.True(t, data)
			assert.NotZero(t, mem)
			events = append(events, "clear")
		}
		api.encode = func(uintptr, llamaBatch) int32 {
			assert.Fail(t, "decoder-only model must not call encode")
			return 0
		}
		api.decode = func(uintptr, llamaBatch) int32 {
			events = append(events, "decode")
			return 0
		}
		vec := [3]float32{0, 1, 0}
		api.sequenceEmbed = func(uintptr, int32) unsafe.Pointer { return unsafe.Pointer(&vec[0]) }

		text, err := newLlamaText(api, dev, "qwen3.gguf", 0)
		require.NoError(t, err)
		defer func() { require.NoError(t, text.Close()) }()
		_, err = text.infer(t.Context(), []int{10, 20, 30})
		require.NoError(t, err)
		_, err = text.infer(t.Context(), []int{40, 50})
		require.NoError(t, err)
		assert.Equal(t, []string{"clear", "decode", "clear", "decode"}, events)
	})

	t.Run("encoder-decoder model is rejected", func(t *testing.T) {
		api, dev := fakeLlamaAPI()
		api.hasEncoder = func(uintptr) bool { return true }
		api.hasDecoder = func(uintptr) bool { return true }
		_, err := newLlamaText(api, dev, "t5.gguf", 0)
		require.ErrorIs(t, err, errNotEmbeddingModel)
		require.ErrorContains(t, err, "encoder-decoder")
	})
}

func TestLlamaTokenizeFromGGUF(t *testing.T) {
	t.Run("uses GGUF vocab, handles negative resize, truncates preserving trailing SEP/EOS", func(t *testing.T) {
		api, dev := fakeLlamaAPI()
		api.ctxTrain = func(uintptr) int32 { return 5 }
		api.vocabSEP = func(uintptr) int32 { return 999 }
		api.vocabEOS = func(uintptr) int32 { return 888 }
		var calls int
		api.tokenize = func(vocab uintptr, text *byte, textLen int32, out *int32, maxOut int32, addSpecial bool, parseSpecial bool) int32 {
			assert.Equal(t, uintptr(77), vocab)
			assert.True(t, addSpecial)
			assert.True(t, parseSpecial)
			calls++
			want := []int32{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 999}
			if int(maxOut) < len(want) {
				return -int32(len(want))
			}
			copy(unsafe.Slice(out, len(want)), want)
			return int32(len(want))
		}

		text, err := newLlamaText(api, dev, "model.gguf", 0)
		require.NoError(t, err)
		defer func() { require.NoError(t, text.Close()) }()

		ids, err := text.tokenize("long input")
		require.NoError(t, err)
		assert.Equal(t, 2, calls)
		assert.Equal(t, []int{1, 2, 3, 4, 999}, ids)
	})

	t.Run("empty tokenization falls back to EOS or BOS", func(t *testing.T) {
		api, dev := fakeLlamaAPI()
		api.vocabEOS = func(uintptr) int32 { return 2 }
		api.tokenize = func(uintptr, *byte, int32, *int32, int32, bool, bool) int32 { return 0 }

		text, err := newLlamaText(api, dev, "model.gguf", 0)
		require.NoError(t, err)
		defer func() { require.NoError(t, text.Close()) }()

		ids, err := text.tokenize("")
		require.NoError(t, err)
		assert.Equal(t, []int{2}, ids)
	})
}

func TestLlamaContextGrowth(t *testing.T) {
	t.Run("batch budget does not shorten individual inputs", func(t *testing.T) {
		api, dev := fakeLlamaAPI()
		api.ctxTrain = func(uintptr) int32 { return 8192 }
		text, err := newLlamaText(api, dev, "long.gguf", 1024)
		require.NoError(t, err)
		defer func() { require.NoError(t, text.Close()) }()
		assert.Equal(t, 1024, text.batchTokens())
		ids, err := text.tokenize(strings.Repeat("x", 9000))
		require.NoError(t, err)
		assert.Len(t, ids, 8192)
	})

	for _, tc := range []struct {
		name           string
		encode, causal bool
		pool           int32
	}{
		{"encoder", true, false, llamaPoolingMean},
		{"bidirectional decoder", false, false, llamaPoolingMean},
		{"causal last token", false, true, llamaPoolingLast},
		{"causal mean", false, true, llamaPoolingMean},
	} {
		t.Run(tc.name+" grows to fit a long input", func(t *testing.T) {
			api, dev := fakeLlamaAPI()
			dev.isCPU = true // Reuse the same worker for all three requests.
			api.ctxTrain = func(uintptr) int32 { return 40960 }
			api.hasEncoder = func(uintptr) bool { return tc.encode }
			api.hasDecoder = func(uintptr) bool { return !tc.encode }
			api.poolingType = func(uintptr) int32 { return tc.pool }
			api.getCausalAttn = func(uintptr) bool { return tc.causal }
			var params []llamaContextParams
			var freed []uintptr
			api.initContext = func(_ uintptr, p llamaContextParams) uintptr {
				params = append(params, p)
				return uintptr(len(params))
			}
			api.freeContext = func(h uintptr) { freed = append(freed, h) }
			var sizes []int32
			run := func(h uintptr, b llamaBatch) int32 {
				p := params[h-1]
				sizes = append(sizes, b.tokenCount)
				assert.GreaterOrEqual(t, p.getUint32(contextNCtx), uint32(b.tokenCount))
				assert.GreaterOrEqual(t, p.getUint32(contextNBatch), uint32(b.tokenCount))
				if tc.causal && tc.pool == llamaPoolingLast {
					assert.LessOrEqual(t, p.getUint32(contextNUBatch), uint32(2048))
				} else {
					assert.GreaterOrEqual(t, p.getUint32(contextNUBatch), uint32(b.tokenCount))
				}
				return 0
			}
			api.encode, api.decode = run, run
			v := [3]float32{1, 2, 3}
			api.sequenceEmbed = func(uintptr, int32) unsafe.Pointer { return unsafe.Pointer(&v[0]) }
			text, err := newLlamaText(api, dev, "long.gguf", 0)
			require.NoError(t, err)
			require.Len(t, params, 1)
			assert.Less(t, params[0].getUint32(contextNCtx), uint32(40960))
			for _, n := range []int{35000, 35000, 17} {
				ids, err := text.tokenize(strings.Repeat("x", n))
				require.NoError(t, err)
				_, err = text.infer(t.Context(), ids)
				require.NoError(t, err)
			}
			assert.Equal(t, []int32{35000, 35000, 17}, sizes)
			assert.Len(t, params, 2)
			assert.Equal(t, []uintptr{1}, freed)
			require.NoError(t, text.Close())
			assert.Equal(t, []uintptr{1, 2}, freed)
		})
	}
	t.Run("failed growth preserves the short context", func(t *testing.T) {
		api, dev := fakeLlamaAPI()
		dev.isCPU = true
		api.ctxTrain = func(uintptr) int32 { return 8192 }
		api.initContext = func(_ uintptr, p llamaContextParams) uintptr {
			if p.getUint32(contextNCtx) > 2048 {
				return 0
			}
			return 7
		}
		var freed []uintptr
		api.freeContext = func(h uintptr) { freed = append(freed, h) }
		v := [3]float32{1, 2, 3}
		api.sequenceEmbed = func(h uintptr, _ int32) unsafe.Pointer {
			assert.Equal(t, uintptr(7), h)
			return unsafe.Pointer(&v[0])
		}
		text, err := newLlamaText(api, dev, "long.gguf", 0)
		require.NoError(t, err)
		_, err = text.infer(t.Context(), make([]int, 3000))
		require.ErrorContains(t, err, "3000")
		assert.Empty(t, freed)
		got, err := text.infer(t.Context(), []int{1})
		require.NoError(t, err)
		assert.Equal(t, v[:], got)
		require.NoError(t, text.Close())
		assert.Equal(t, []uintptr{7}, freed)
	})
}

func TestOpenTextRuntimeFallback(t *testing.T) {
	t.Run("uses GPU when available", func(t *testing.T) {
		gpu := &closeCounter{}
		specs := []textEngineSpec{
			{name: "gpu", match: matchAlways, open: func(context.Context, engineEnv, error) (textRuntime, error) { return gpu, nil }},
			{name: "cpu", match: matchAlways, open: func(context.Context, engineEnv, error) (textRuntime, error) {
				require.Fail(t, "CPU fallback must not run when GPU succeeds")
				return nil, nil
			}},
		}
		got, err := selectTextEngine(t.Context(), engineEnv{}, specs)
		require.NoError(t, err)
		assert.Same(t, gpu, got)
	})

	t.Run("falls back to CPU with GPU error as reason", func(t *testing.T) {
		gpuErr := errors.New("no Vulkan GPU")
		var gotReason error
		cpu := &closeCounter{}
		specs := []textEngineSpec{
			{name: "gpu", match: matchAlways, open: func(context.Context, engineEnv, error) (textRuntime, error) { return nil, gpuErr }},
			{name: "cpu", match: matchAlways, open: func(_ context.Context, _ engineEnv, reason error) (textRuntime, error) {
				gotReason = reason
				return cpu, nil
			}},
		}
		got, err := selectTextEngine(t.Context(), engineEnv{}, specs)
		require.NoError(t, err)
		assert.Same(t, cpu, got)
		require.ErrorIs(t, gotReason, gpuErr)
	})

	t.Run("joins GPU and CPU errors when both fail", func(t *testing.T) {
		gpuErr := errors.New("gpu failed")
		cpuErr := errors.New("cpu failed")
		specs := []textEngineSpec{
			{name: "gpu", match: matchAlways, open: func(context.Context, engineEnv, error) (textRuntime, error) { return nil, gpuErr }},
			{name: "cpu", match: matchAlways, open: func(context.Context, engineEnv, error) (textRuntime, error) { return nil, cpuErr }},
		}
		_, err := selectTextEngine(t.Context(), engineEnv{}, specs)
		require.ErrorIs(t, err, gpuErr)
		require.ErrorIs(t, err, cpuErr)
	})

	t.Run("openLlamaTextRuntime fails when llama library is missing", func(t *testing.T) {
		_, err := openLlamaTextRuntime("missing.gguf", filepath.Join(t.TempDir(), "runtime"), 0)
		require.ErrorIs(t, err, errLlamaUnavailable)
	})
}

func TestLlamaInferBatchHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c := newLlamaContext(1, 16)
	defer c.pinner.Unpin()
	idle := make(chan *llamaContext, 1)
	idle <- c
	text := &llamaText{
		api: &llamaAPI{
			encode: func(uintptr, llamaBatch) int32 {
				assert.Fail(t, "encode must not run for a canceled context")
				return 0
			},
		},
		maxTokens: 16,
		useEncode: true,
		idle:      idle,
	}
	for range 32 {
		_, err := text.inferBatch(ctx, [][]int{{101, 102}})
		require.ErrorIs(t, err, context.Canceled)
	}
}

func TestLlamaLog(t *testing.T) {
	var api llamaAPI
	send := func(level uintptr, msg string) {
		raw := append([]byte(msg), 0)
		api.log(level, &raw[0], 0)
	}
	// Non-warning levels and nil text are ignored.
	send(2, "info message\n")
	api.log(ggmlLogError, nil, 0)
	assert.Empty(t, api.lastLog())

	// C passes enum ggml_log_level as a 32-bit int; AAPCS64 leaves upper
	// register bits unspecified. Whitespace-only chunks (common from llama.cpp)
	// must not consume ring slots or leave empty segments in lastLog.
	const dirtyUpper = uintptr(0xdeadbeef) << 32
	send(dirtyUpper|ggmlLogWarn, "first warning\n")
	send(ggmlLogWarn, "   \n")
	send(dirtyUpper|ggmlLogError, "  second error  \n")
	assert.Equal(t, "first warning; second error", api.lastLog())

	// Ring keeps the 8 newest non-empty entries, oldest first.
	for i := range 8 {
		send(ggmlLogWarn, string(rune('a'+i)))
	}
	assert.Equal(t, "a; b; c; d; e; f; g; h", api.lastLog())
}

func TestLlamaBackendPreloadDeps(t *testing.T) {
	makePackDir := func(t *testing.T) (packDir, backendPath string) {
		t.Helper()
		packDir = t.TempDir()
		for _, name := range []string{
			"ggml-cuda.dll",
			"cublas64_13.dll",
			"cublasLt64_13.dll",
			"cudart64_13.dll",
			"extra.dll",
			"manifest.json",
		} {
			require.NoError(t, os.WriteFile(filepath.Join(packDir, name), []byte(name), 0o600))
		}
		require.NoError(t, os.MkdirAll(filepath.Join(packDir, "subdir.dll"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(packDir, "subdir.dll", "nested.dll"), []byte("nested"), 0o600))
		return packDir, filepath.Join(packDir, "ggml-cuda.dll")
	}

	t.Run("loads dependencies from pack dir before backend and keeps handles open", func(t *testing.T) {
		packDir, backendPath := makePackDir(t)
		api, _ := fakeLlamaAPI()
		api.backendGOOS = "windows"

		var events []string
		var closed []uintptr
		var nextHandle uintptr = 10
		api.backendLibOps = libraryOps{
			open: func(path string) (uintptr, error) {
				events = append(events, "open:"+path)
				nextHandle++
				return nextHandle, nil
			},
			close: func(h uintptr) error {
				closed = append(closed, h)
				return nil
			},
		}
		api.loadBackend = func(path string) uintptr {
			events = append(events, "load:"+path)
			return 0x999
		}

		require.NoError(t, api.loadBackendLibrary(backendPath))
		assert.Equal(t, []string{
			"open:" + filepath.Join(packDir, "cudart64_13.dll"),
			"open:" + filepath.Join(packDir, "cublasLt64_13.dll"),
			"open:" + filepath.Join(packDir, "cublas64_13.dll"),
			"open:" + filepath.Join(packDir, "extra.dll"),
			"load:" + backendPath,
		}, events)
		assert.Empty(t, closed, "successful preload must keep dependency handles open")
		assert.Equal(t, []uintptr{11, 12, 13, 14}, api.backendDeps)

		// Repeated load is idempotent and leaves handles open without reloading.
		require.NoError(t, api.loadBackendLibrary(backendPath))
		assert.Len(t, events, 5)
		assert.Empty(t, closed)
		assert.Equal(t, []uintptr{11, 12, 13, 14}, api.backendDeps)
	})

	t.Run("partial preload failure closes already opened handles in reverse order", func(t *testing.T) {
		packDir, backendPath := makePackDir(t)
		api, _ := fakeLlamaAPI()
		api.backendGOOS = "windows"

		openErr := errors.New("missing dependency")
		var opened []string
		var closed []uintptr
		var nextHandle uintptr = 20
		api.backendLibOps = libraryOps{
			open: func(path string) (uintptr, error) {
				opened = append(opened, path)
				if filepath.Base(path) == "cublas64_13.dll" {
					return 0, openErr
				}
				nextHandle++
				return nextHandle, nil
			},
			close: func(h uintptr) error {
				closed = append(closed, h)
				return nil
			},
		}
		api.loadBackend = func(string) uintptr {
			require.Fail(t, "loadBackend must not run after preload failure")
			return 0
		}

		err := api.loadBackendLibrary(backendPath)
		require.ErrorIs(t, err, errLlamaUnavailable)
		require.ErrorIs(t, err, openErr)
		require.ErrorContains(t, err, "cublas64_13.dll")
		assert.Equal(t, []string{
			filepath.Join(packDir, "cudart64_13.dll"),
			filepath.Join(packDir, "cublasLt64_13.dll"),
			filepath.Join(packDir, "cublas64_13.dll"),
		}, opened)
		assert.Equal(t, []uintptr{22, 21}, closed)
		assert.Empty(t, api.backendDeps)
		assert.False(t, api.loadedBackends[backendPath])
	})

	t.Run("backend load failure closes all preloaded handles in reverse order", func(t *testing.T) {
		_, backendPath := makePackDir(t)
		api, _ := fakeLlamaAPI()
		api.backendGOOS = "windows"
		api.logTail = []string{"cuda driver version is insufficient"}

		var closed []uintptr
		var nextHandle uintptr = 30
		api.backendLibOps = libraryOps{
			open: func(string) (uintptr, error) {
				nextHandle++
				return nextHandle, nil
			},
			close: func(h uintptr) error {
				closed = append(closed, h)
				return nil
			},
		}
		api.loadBackend = func(string) uintptr { return 0 }

		err := api.loadBackendLibrary(backendPath)
		require.ErrorIs(t, err, errLlamaUnavailable)
		require.ErrorContains(t, err, "ggml-cuda.dll")
		require.ErrorContains(t, err, "cuda driver version is insufficient")
		assert.Equal(t, []uintptr{34, 33, 32, 31}, closed)
		assert.Empty(t, api.backendDeps)
		assert.False(t, api.loadedBackends[backendPath])
	})

	t.Run("non-Windows skips sibling DLL preloading", func(t *testing.T) {
		_, backendPath := makePackDir(t)
		api, _ := fakeLlamaAPI()
		api.backendGOOS = "linux"
		api.backendLibOps = libraryOps{
			open: func(path string) (uintptr, error) {
				require.Failf(t, "non-Windows must not preload sibling DLLs", "unexpected open(%s)", path)
				return 0, nil
			},
			close: func(uintptr) error {
				require.Fail(t, "non-Windows must not close preloaded handles")
				return nil
			},
		}
		var loaded string
		api.loadBackend = func(path string) uintptr {
			loaded = path
			return 0x555
		}

		require.NoError(t, api.loadBackendLibrary(backendPath))
		assert.Equal(t, backendPath, loaded)
		assert.Empty(t, api.backendDeps)
	})
}

func TestLlamaRetriesFailedLoad(t *testing.T) {
	llamaMu.Lock()
	loaded := llamaLoaded
	llamaMu.Unlock()
	_, err := loadLlama(t.TempDir())
	require.ErrorIs(t, err, errLlamaUnavailable)
	library := os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if library == "" || loaded != nil {
		t.Skip("needs KIT_EMBED_TEST_LIBRARY and a process that has not loaded llama.cpp")
	}
	// A CPU-only runtime directory without llama.cpp is a supported fixture.
	if _, err := os.Stat(filepath.Join(filepath.Dir(library), llamaLibrary)); err != nil {
		t.Skip(err)
	}
	api, err := loadLlama(filepath.Dir(library))
	require.NoError(t, err, "a failed load must not block a later bundle")
	assert.Equal(t, filepath.Dir(library), api.dir)
}

func nativeTextFixture(t *testing.T) (dir, library string) {
	t.Helper()
	dir, library = os.Getenv("KIT_EMBED_TEST_DIR"), os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if dir == "" || library == "" {
		t.Skip("set KIT_EMBED_TEST_DIR and KIT_EMBED_TEST_LIBRARY for native parity")
	}
	return dir, library
}

func openNativeGPUText(t *testing.T, dir, library string) *llamaText {
	t.Helper()
	gguf := nativeTextModelPath(dir)
	rt, err := openLlamaTextRuntime(gguf, library, 0)
	// Skip hosts without a GPU or the GGUF model; fail anything else.
	if errors.Is(err, errLlamaUnavailable) && os.Getenv("KIT_EMBED_TEST_REQUIRE_GPU") == "" {
		t.Skip(err)
	}
	require.NoError(t, err)
	gpu, ok := rt.(*llamaText)
	require.True(t, ok)
	t.Cleanup(func() { require.NoError(t, gpu.Close()) })
	return gpu
}

// TestNativeGPUParity compares llama.cpp on the GPU with llama.cpp on the CPU
// and with Ollama. It skips where llama.cpp finds no GPU; set
// KIT_EMBED_TEST_REQUIRE_GPU to fail instead.
func TestNativeGPUParity(t *testing.T) {
	dir, library := nativeTextFixture(t)
	gguf := nativeTextModelPath(dir)
	gpu := openNativeGPUText(t, dir, library)
	t.Log("nomic-embed-text runs on " + gpu.placement())
	cpu, err := openLlamaCPUTextRuntime(gguf, library, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, cpu.Close()) }()
	assert.True(t, cpu.isCPU())
	assert.False(t, gpu.isCPU())
	worst, deviation := 1.0, 0.0
	for _, sample := range embedtest.Load(t, "testdata/ollama.json") {
		ids, err := gpu.tokenize(sample.Input)
		require.NoError(t, err)
		left, err := gpu.infer(t.Context(), ids)
		require.NoError(t, err)
		right, err := cpu.infer(t.Context(), ids)
		require.NoError(t, err)
		sample.AssertParity(t, left)
		cosine, difference := compareUnit(left, right)
		worst, deviation = min(worst, cosine), max(deviation, difference)
		// The default Nomic fixture has a stricter bound than the general CPU/GPU target.
		assert.GreaterOrEqual(t, cosine, 0.9999, "%.60s", sample.Input)
	}
	t.Logf("GPU against CPU: minimum cosine %.7f, maximum normalized component difference %.6f", worst, deviation)
}

// compareUnit returns the cosine similarity of a and b and the largest
// component difference after L2 normalization.
func compareUnit(a, b []float32) (float64, float64) {
	var dot, left, right float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		left += float64(a[i]) * float64(a[i])
		right += float64(b[i]) * float64(b[i])
	}
	left, right = math.Sqrt(left), math.Sqrt(right)
	var difference float64
	for i := range a {
		difference = max(difference, math.Abs(float64(a[i])/left-float64(b[i])/right))
	}
	return dot / (left * right), difference
}

// testdata/projected.gguf is a synthetic one-layer BERT with an eight-token
// vocabulary, eight hidden units and two stacked identity matrices for its
// output projection. No pretrained weights or network access are needed.
func TestNativeProjectedEmbedding(t *testing.T) {
	_, library := nativeTextFixture(t)
	rt, err := openLlamaCPUTextRuntime("testdata/projected.gguf", library, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, rt.Close()) }()
	require.Equal(t, 16, rt.dimensions())
	ids, err := rt.tokenize("hello")
	require.NoError(t, err)
	vector, err := rt.infer(t.Context(), ids)
	require.NoError(t, err)
	require.Len(t, vector, 16)
	assert.Equal(t, vector[:8], vector[8:])
	assert.True(t, validVector(vector, 16))
}

func TestModelShortening(t *testing.T) {
	for _, tc := range []struct {
		name          string
		width         int
		requested     int
		first, second float64
	}{
		// Full mean is 1. The centered prefix is (3,4), with norm 5.
		{"nomic-embed-text-v1.5", 768, 2, 0.6, 0.8},
		{"Qwen3 Embedding 0.6b", 1024, 32, 4 / math.Sqrt(41), 5 / math.Sqrt(41)},
		{"other", 768, 2, 4 / math.Sqrt(41), 5 / math.Sqrt(41)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, dev := fakeLlamaAPI()
			api.outputWidth = func(uintptr) int32 { return int32(tc.width) }
			api.modelMeta = func(_ uintptr, key string, dst *byte, size uintptr) int32 {
				require.Equal(t, "general.name", key)
				return int32(copy(unsafe.Slice(dst, size), tc.name))
			}
			vector := make([]float32, tc.width)
			vector[0], vector[1], vector[tc.width-1] = 4, 5, float32(tc.width-9)
			api.sequenceEmbed = func(uintptr, int32) unsafe.Pointer { return unsafe.Pointer(&vector[0]) }
			m := openTestModels(t)
			defer func() { require.NoError(t, m.Close()) }()
			m.openText = func(context.Context, string, string, string) (*model, error) {
				rt, err := newLlamaText(api, dev, "local.gguf", 0)
				require.NoError(t, err)
				return newModel(rt), nil
			}
			full, _, _, err := m.embedAllFor(t.Context(), "org/model", 0, []string{"a"})
			require.NoError(t, err)
			require.Len(t, full[0], tc.width)
			assert.Zero(t, full[0][2], "full-width vectors keep their original direction")
			out, _, _, err := m.embedAllFor(t.Context(), "org/model", tc.requested, []string{"a"})
			require.NoError(t, err)
			require.Len(t, out[0], tc.requested)
			assert.InDelta(t, tc.first, out[0][0], 1e-6)
			assert.InDelta(t, tc.second, out[0][1], 1e-6)
			if tc.name == "Qwen3 Embedding 0.6b" {
				_, _, _, err = m.embedAllFor(t.Context(), "org/model", 31, []string{"a"})
				require.ErrorAs(t, err, new(*invalidDimensionsError))
			}
		})
	}
}
