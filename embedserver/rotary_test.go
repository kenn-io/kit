//go:build darwin && arm64

package embedserver

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestToHalf(t *testing.T) {
	for _, tc := range []struct {
		in   float32
		want uint16
	}{
		{1, 0x3c00},
		{-2, 0xc000},
		{65504, 0x7bff},
		{65520, 0x7c00},                 // rounds up past the largest finite value
		{6.1035156e-05, 0x0400},         // smallest normal
		{5.9604645e-08, 0x0001},         // smallest subnormal
		{2.9802322e-08, 0x0000},         // tie between zero and the smallest subnormal
		{1 + 1.0/2048, 0x3c00},          // tie rounds to even
		{1 + 3.0/2048, 0x3c02},          // tie rounds to even
		{float32(math.Inf(-1)), 0xfc00}, // infinity
		{float32(math.Copysign(0, -1)), 0x8000},
	} {
		assert.Equal(t, tc.want, toHalf(tc.in), "%g", tc.in)
	}
	for h := range 1 << 16 {
		if h&0x7c00 == 0x7c00 && h&0x3ff != 0 {
			continue // NaN payloads
		}
		require.Equal(t, uint16(h), toHalf(fromHalf(uint16(h))), "%#04x", h)
	}
}

func TestRewriteRotaryRejectsUnexpectedGraph(t *testing.T) {
	node := newNode("Identity", []string{"input_ids"}, []string{"out"})
	graph := protowire.AppendTag(nil, graphNode, protowire.BytesType)
	graph = protowire.AppendBytes(graph, node.raw)
	model := protowire.AppendTag(nil, 7, protowire.BytesType)
	model = protowire.AppendBytes(model, graph)
	_, err := rewriteRotary(model, 2048)
	require.ErrorContains(t, err, "inverse frequencies")
	_, err = rewriteRotary([]byte{0xff}, 2048)
	require.Error(t, err)
}
