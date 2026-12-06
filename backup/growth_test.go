package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func BenchmarkAttachmentHistoryGrowth(b *testing.B) {
	for _, size := range []int{100, 1000} {
		b.Run(fmt.Sprintf("prune/%d", size), func(b *testing.B) {
			largeRepo, _, _ := buildAttachmentHistory(b, 0, size)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				b.StopTimer()
				root := filepath.Join(b.TempDir(), "repo")
				require.NoError(b, os.CopyFS(root, os.DirFS(largeRepo.Root())))
				r, err := Open(root)
				require.NoError(b, err)
				b.StartTimer()
				_, err = Prune(b.Context(), r, newTestApp(), PruneOptions{})
				require.NoError(b, err)
			}
		})
		b.Run(fmt.Sprintf("create/%d", size), func(b *testing.B) {
			r, opts, add := buildAttachmentHistory(b, 0, size)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				b.StopTimer()
				add()
				b.StartTimer()
				_, err := Create(b.Context(), r, newTestApp(), opts)
				require.NoError(b, err)
			}
		})
	}
}
