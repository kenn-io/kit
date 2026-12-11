package embedserver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeSharedTensors(t *testing.T) {
	parent, err := createNativeTensorBuffer()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, parent.Close()) })
	worker, err := openNativeTensorBuffer(parent.name)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, worker.Close()) })
	input, err := parent.floats(4)
	require.NoError(t, err)
	copy(input, []float32{1, 2, 3, 4})
	actual, err := worker.floats(4)
	require.NoError(t, err)
	assert.Equal(t, []float32{1, 2, 3, 4}, actual)
	actual[0] = 5
	assert.InDelta(t, 5, input[0], 0, "worker output reuses the mapping without a pipe copy")
	_, err = parent.floats(nativeTensorBytes/4 + 1)
	require.Error(t, err)
	_, err = parent.floats(-1)
	require.Error(t, err)
}
