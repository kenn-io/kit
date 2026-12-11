package sqlitevec

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/vector"
)

func TestRescoreNeighborsRejectsMissingVectors(t *testing.T) {
	store := Store[int64, int64]{}
	_, err := store.rescoreNeighbors(t.Context(), vector.Vector{1}, []scanNeighbor{{rowid: 1}}, nil, 1)
	require.Error(t, err)
}

func TestScanCandidatesGrowsAfterPartialTrim(t *testing.T) {
	top := scanCandidates{
		n: 2, margin: 1, dimension: 1,
		buf: make([]scanNeighbor, 0, 4), vectors: make([]byte, 0, 16),
	}
	vec := []byte{0, 0, 0, 0}
	for i, distance := range []float32{0.5, 0.9, 1.899, 1.9001} {
		require.True(t, top.add(int64(i), distance, vec))
	}
	require.Len(t, top.buf, 3)
	require.GreaterOrEqual(t, cap(top.buf), 2*len(top.buf))
}

func BenchmarkScanCandidatesTiedFallback(b *testing.B) {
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
				processed := 0
				for i := range count {
					processed++
					if !top.add(int64(i), 0, vec) {
						break
					}
				}
				if processed < count {
					b.ReportMetric(float64(processed), "candidates-before-fallback/op")
				}
			}
		})
	}
}

func BenchmarkScanCandidatesOneDropPerTrim(b *testing.B) {
	vec := make([]byte, 768*4)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		top := scanCandidates{
			n: 200, margin: 1, dimension: 768,
			buf: make([]scanNeighbor, 0, 400), vectors: make([]byte, 0, 400*len(vec)),
		}
		var rowid int64
		for i := range 199 {
			require.True(b, top.add(rowid, float32(0.3+float64(i)*0.0015), vec), "unexpected fallback")
			rowid++
		}
		require.True(b, top.add(rowid, 0.8, vec), "unexpected fallback")
		rowid++
		for i := range 200 {
			require.True(b, top.add(rowid, float32(1.602+float64(i)*0.001), vec), "unexpected fallback")
			rowid++
		}
		for i := range 199 {
			// Each improvement moves the cutoff past one retained tail candidate.
			require.True(b, top.add(rowid, float32(0.799-float64(i)*0.001), vec), "unexpected fallback")
			rowid++
		}
		if got := len(top.result()); got != 399 {
			require.Equal(b, 399, got)
		}
	}
}
