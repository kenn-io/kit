package sqlitevec

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func BenchmarkScanCandidatesTied(b *testing.B) {
	for _, count := range []int{1024, 4096, 16384} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			vec := []byte{0, 0, 0, 0}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				top := scanCandidates{
					n: 200, margin: 1, dimension: 1,
					buf: make([]scanNeighbor, 0, 400), vectors: make([]byte, 0, 1600),
				}
				for i := range count {
					top.add(int64(i), 0, vec)
				}
				require.Len(b, top.result(), count)
			}
		})
	}
}
