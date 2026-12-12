package embedserver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/kit/internal/embedassets"
)

func TestPoolText(t *testing.T) {
	hidden := []float32{2, 4, 6, 8}
	assert.Equal(t, []float32{4, 6}, poolText(hidden, 2, 2, embedassets.PoolingMean))
	assert.Equal(t, []float32{2, 4}, poolText(hidden, 2, 2, embedassets.PoolingCLS))
}
