package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func BenchmarkAttachmentHistoryGrowth(b *testing.B) {
	const large = 1000
	for _, size := range []int{100, large} {
		b.Run(fmt.Sprintf("prune/%d", size), func(b *testing.B) {
			templateRepo, _, _ := buildAttachmentHistory(b, 0, size)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				b.StopTimer()
				root := filepath.Join(b.TempDir(), "repo")
				require.NoError(b, os.CopyFS(root, os.DirFS(templateRepo.Root())))
				r, err := Open(root)
				require.NoError(b, err)
				b.StartTimer()
				_, err = Prune(b.Context(), r, newTestApp(), PruneOptions{})
				require.NoError(b, err)
			}
		})
		b.Run(fmt.Sprintf("create/%d", size), func(b *testing.B) {
			templateRepo, templateOpts, add := buildAttachmentHistory(b, large-size, size)
			// Stage one new attachment beyond the template history so every
			// measured Create commits the same incremental delta against an
			// equalized live attachment count.
			add()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				b.StopTimer()
				iterDir := b.TempDir()
				repoRoot := filepath.Join(iterDir, "repo")
				require.NoError(b, os.CopyFS(repoRoot, os.DirFS(templateRepo.Root())))
				dataDir := filepath.Join(iterDir, "data")
				require.NoError(b, os.CopyFS(dataDir, os.DirFS(templateOpts.DataDir)))
				cacheDir := filepath.Join(iterDir, "cache")
				require.NoError(b, os.CopyFS(cacheDir, os.DirFS(templateOpts.CacheDir)))
				r, err := Open(repoRoot)
				require.NoError(b, err)
				opts := createOpts(
					filepath.Join(dataDir, filepath.Base(templateOpts.DBPath)),
					filepath.Join(dataDir, filepath.Base(templateOpts.ContentDir)),
					dataDir,
					cacheDir,
				)
				b.StartTimer()
				_, err = Create(b.Context(), r, newTestApp(), opts)
				require.NoError(b, err)
			}
		})
	}
}
