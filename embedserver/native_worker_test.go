package embedserver

import (
	"bytes"
	"encoding/binary"
	"math"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeFrames(t *testing.T) {
	request := nativeRequest{Tokens: []int{101, 123, 102}, TokenBatch: [][]int{{101, 102}, {101, 123, 102}}, Pixels: nativeFloats{1, -2, math.SmallestNonzeroFloat32}, Shape: []int64{1, 3, 1, 1}}
	var buffer bytes.Buffer
	require.NoError(t, writeNativeFrame(&buffer, request))
	var actual nativeRequest
	require.NoError(t, readNativeFrame(&buffer, &actual))
	assert.Equal(t, request, actual)
	for _, size := range []uint32{0, nativeFrameLimit + 1} {
		buffer.Reset()
		require.NoError(t, binary.Write(&buffer, binary.LittleEndian, size))
		require.Error(t, readNativeFrame(&buffer, &actual))
	}
	var tensor nativeFloats
	assert.Error(t, tensor.GobDecode([]byte{1}))
}

func TestNativeTextBatchValidation(t *testing.T) {
	for _, ids := range [][][]int{nil, {{}}, {make([]int, 2049)}, make([][]int, maxBatchInputs+1), {make([]int, 2048), make([]int, 2048), {101}}} {
		require.Error(t, validateNativeTextBatch(ids))
	}
	assert.NoError(t, validateNativeTextBatch([][]int{{101, 102}, {101, 123, 102}}))
	assert.NoError(t, validateNativeTextBatch([][]int{make([]int, 2048), make([]int, 2048)}))
}

func TestNativeImageValidation(t *testing.T) {
	for _, model := range []string{"yunet.onnx", "glintr100.onnx"} {
		request, ok := nativeImageRequest(model, 1)
		require.True(t, ok)
		request.Pixels = make(nativeFloats, int(request.Shape[0]*request.Shape[1]*request.Shape[2]*request.Shape[3]))
		assert.True(t, validNativeImage(model, request))
		request.Lengths[0]++
		assert.False(t, validNativeImage(model, request))
	}
	_, ok := nativeImageRequest("yunet.onnx", 16)
	assert.False(t, ok)
	_, ok = nativeImageRequest("glintr100.onnx", 17)
	assert.False(t, ok)
	_, ok = nativeImageRequest("unknown.onnx", 1)
	assert.False(t, ok)
}

func TestNativeWorkerRejectsInvalidInitialization(t *testing.T) {
	var input, output bytes.Buffer
	request := nativeRequest{Init: &nativeInit{Library: filepath.Join(t.TempDir(), "runtime.dll"), Model: "relative.onnx", API: 22}}
	require.NoError(t, writeNativeFrame(&input, request))
	assert.ErrorContains(t, ServeNativeWorker(t.Context(), &input, &output), "invalid native worker initialization")
}
