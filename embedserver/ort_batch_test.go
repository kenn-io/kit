package embedserver

import (
	"testing"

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
