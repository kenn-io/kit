package packstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/pack"
)

func TestSweepOrphansRemovesOnlyUnreferencedLooseContent(t *testing.T) {
	layout := layoutForStoreTest(t)
	catalog := newMaintenanceCatalog()
	live := writeMaintenanceLoose(t, layout, []byte("referenced content"))
	catalog.addLoose(live, layout.LoosePath(live))
	orphan := writeMaintenanceLoose(t, layout, []byte("content nothing references"))
	maintainer := newMaintainerForTest(t, catalog, layout, DefaultLimits())

	stats, err := maintainer.SweepOrphans(t.Context())

	require.NoError(t, err)
	assert.Equal(t, 1, stats.LooseOrphansRemoved)
	assert.False(t, stats.Suppressed)
	assert.NoFileExists(t, layout.LoosePath(orphan))
	assert.FileExists(t, layout.LoosePath(live), "referenced content stays loose; sweeping does not pack it")
}

func TestSweepOrphansKeepsEverythingWhenReferencesAreIncomplete(t *testing.T) {
	layout := layoutForStoreTest(t)
	catalog := newMaintenanceCatalog()
	catalog.referencesComplete = false
	orphan := writeMaintenanceLoose(t, layout, []byte("reachability unknown"))
	maintainer := newMaintainerForTest(t, catalog, layout, DefaultLimits())

	stats, err := maintainer.SweepOrphans(t.Context())

	require.NoError(t, err)
	assert.True(t, stats.Suppressed)
	assert.Zero(t, stats.LooseOrphansRemoved)
	assert.FileExists(t, layout.LoosePath(orphan))
}

func TestSweepOrphansSucceedsBeforeTheStoreRootExists(t *testing.T) {
	layout, err := NewLayout(filepath.Join(t.TempDir(), "not-yet-written"), LayoutOptions{
		Staging: StagingStoreDirectory, StagingDir: "tmp",
	})
	require.NoError(t, err)
	maintainer := newMaintainerForTest(t, newMaintenanceCatalog(), layout, DefaultLimits())

	stats, err := maintainer.SweepOrphans(t.Context())

	require.NoError(t, err)
	assert.Equal(t, OrphanSweepStats{}, stats)
}

func TestSweepOrphansContinuesPastAnOrphanItCannotRemove(t *testing.T) {
	tests := []struct {
		name string
		deny func(t *testing.T, maintainer *Maintainer, blockedPath string)
	}{
		{
			name: "pin acquisition denied",
			deny: func(_ *testing.T, maintainer *Maintainer, blockedPath string) {
				maintainer.openIdentityPin = func(path string) (identityPin, fs.FileInfo, error) {
					if path == blockedPath {
						return nil, nil, fs.ErrPermission
					}
					return openLooseIdentityPin(path)
				}
			},
		},
		{
			name: "removal claim denied",
			deny: func(t *testing.T, _ *Maintainer, blockedPath string) {
				t.Helper()
				originalCreate := createLooseRemovalAside
				createLooseRemovalAside = func(path string) error {
					if strings.HasPrefix(filepath.Base(path), "."+filepath.Base(blockedPath)+".remove-") {
						return fs.ErrPermission
					}
					return originalCreate(path)
				}
				t.Cleanup(func() { createLooseRemovalAside = originalCreate })
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			layout := layoutForStoreTest(t)
			blocked := writeMaintenanceLoose(t, layout, []byte("first orphan"))
			removable := writeMaintenanceLoose(t, layout, []byte("second orphan"))
			// The sweep visits names in order; deny the first so success proves it continued.
			if removable.String() < blocked.String() {
				blocked, removable = removable, blocked
			}
			maintainer := newMaintainerForTest(t, newMaintenanceCatalog(), layout, DefaultLimits())
			tt.deny(t, maintainer, layout.LoosePath(blocked))

			stats, err := maintainer.SweepOrphans(t.Context())

			require.NoError(t, err)
			assert.Equal(t, OrphanSweepStats{LooseOrphansRemoved: 1, LooseOrphansDeferred: 1}, stats)
			assert.FileExists(t, layout.LoosePath(blocked))
			assert.NoFileExists(t, layout.LoosePath(removable))
		})
	}
}

func TestSweepOrphansWaitsForInFlightWrites(t *testing.T) {
	layout := layoutForStoreTest(t)
	// A write publishes its file before the catalog references it.
	unreferenced := writeMaintenanceLoose(t, layout, []byte("published, not yet referenced"))
	staging := filepath.Join(layout.Root(), "tmp", ".write-partial")
	require.NoError(t, os.MkdirAll(filepath.Dir(staging), 0o700))
	require.NoError(t, os.WriteFile(staging, []byte("partial"), 0o600))
	synctest.Test(t, func(t *testing.T) {
		coordinator := NewCoordinator()
		maintainer, err := NewMaintainer(newMaintenanceCatalog(), layout, MaintainerOptions{Coordinator: coordinator, Limits: DefaultLimits()})
		require.NoError(t, err)
		defer func() { assert.NoError(t, maintainer.Close()) }()
		write, err := coordinator.AcquireMutation(t.Context())
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		_, err = maintainer.SweepOrphans(ctx)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.FileExists(t, layout.LoosePath(unreferenced))
		assert.FileExists(t, staging)
		require.NoError(t, write.Release())
	})
}

func TestSweepOrphansStopsWithinAShardWhenCanceled(t *testing.T) {
	layout := layoutForStoreTest(t)
	first, second := sameShardContents(t)
	orphans := []Hash{writeMaintenanceLoose(t, layout, first), writeMaintenanceLoose(t, layout, second)}
	maintainer := newMaintainerForTest(t, newMaintenanceCatalog(), layout, DefaultLimits())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opened := 0
	maintainer.openIdentityPin = func(path string) (identityPin, fs.FileInfo, error) {
		opened++
		cancel()
		return openLooseIdentityPin(path)
	}

	stats, err := maintainer.SweepOrphans(ctx)

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, opened)
	assert.Equal(t, 1, stats.LooseOrphansRemoved)
	remaining := 0
	for _, orphan := range orphans {
		if _, statErr := os.Stat(layout.LoosePath(orphan)); statErr == nil {
			remaining++
		}
	}
	assert.Equal(t, 1, remaining, "the orphan after cancellation stays in place")
}

// sameShardContents returns two contents whose hashes share a shard directory.
func sameShardContents(t *testing.T) ([]byte, []byte) {
	t.Helper()
	seen := map[string][]byte{}
	for i := 0; ; i++ {
		content := []byte(fmt.Sprintf("orphan %d", i))
		shard := hashForTest(content).String()[:2]
		if earlier, ok := seen[shard]; ok {
			return earlier, content
		}
		seen[shard] = content
	}
}

func TestSweepOrphansUndoesInterruptedRemovals(t *testing.T) {
	layout := layoutForStoreTest(t)
	catalog := newMaintenanceCatalog()
	interrupt := func(content string) (hash Hash, claim string) {
		hash = writeMaintenanceLoose(t, layout, []byte(content))
		return hash, interruptRemoval(t, layout.LoosePath(hash))
	}
	live := func(content string) (Hash, string) {
		hash, claim := interrupt(content)
		catalog.addLoose(hash, layout.LoosePath(hash))
		return hash, claim
	}
	orphan, orphanClaim := interrupt("deleted content")
	again, againClaim := live("content that is referenced again")
	closed, closedClaim := live("content that the store cannot read")
	require.NoError(t, os.Chmod(closedClaim, 0o000))
	rewritten, rewrittenClaim := live("content that was written again")
	writeMaintenanceLoose(t, layout, []byte("content that was written again"))
	damaged, onlyGoodCopy := live("content whose new copy is damaged")
	require.NoError(t, os.WriteFile(layout.LoosePath(damaged), []byte("damaged"), 0o600))
	staging := filepath.Join(filepath.Dir(layout.LoosePath(damaged)), looseRestorePrefix+"partial")
	require.NoError(t, os.WriteFile(staging, nil, 0o600))
	_, claim := interrupt("content in a folder that someone renamed")
	renamed := filepath.Join(filepath.Dir(claim)+".keep", "claimed")
	require.NoError(t, os.Rename(filepath.Dir(claim), filepath.Dir(renamed)))
	maintainer := newMaintainerForTest(t, catalog, layout, DefaultLimits())

	_, err := maintainer.SweepOrphans(t.Context())

	require.ErrorContains(t, err, filepath.Dir(onlyGoodCopy), "someone must replace the damaged copy")
	for _, hash := range []Hash{orphan, again, closed, rewritten} {
		assert.FileExists(t, layout.LoosePath(hash))
	}
	for _, gone := range []string{orphanClaim, againClaim, closedClaim, rewrittenClaim} {
		assert.NoDirExists(t, filepath.Dir(gone))
	}
	for _, kept := range []string{onlyGoodCopy, renamed} {
		assert.FileExists(t, kept)
	}
	assert.NoFileExists(t, staging, "the error must not stop the cleanup of temporary files")

	stats, err := maintainer.SweepOrphans(t.Context())
	require.Error(t, err)
	assert.Equal(t, 1, stats.LooseOrphansRemoved)
	assert.NoFileExists(t, layout.LoosePath(orphan))
	assert.FileExists(t, layout.LoosePath(again))
}

// interruptRemoval leaves path as a removal that was killed halfway does.
func interruptRemoval(t *testing.T, path string) (claim string) {
	t.Helper()
	claim = filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".remove-"+pack.NewPackID(), "claimed")
	require.NoError(t, os.Mkdir(filepath.Dir(claim), 0o700))
	require.NoError(t, os.Rename(path, claim))
	return claim
}

func TestSweepOrphansReportsContentItCannotPutBack(t *testing.T) {
	layout := layoutForStoreTest(t)
	catalog := newMaintenanceCatalog()
	content := []byte(strings.Repeat("content that is referenced again", 100))
	hash := writeMaintenanceLoose(t, layout, content)
	path := layout.LoosePath(hash)
	catalog.addLoose(hash, path)
	claim := interruptRemoval(t, path)
	orphan := writeMaintenanceLoose(t, layout, []byte("deleted content"))
	orphanClaim := interruptRemoval(t, layout.LoosePath(orphan))
	originalPublish, originalSync := publishLooseFile, pack.SyncDir
	t.Cleanup(func() { publishLooseFile, pack.SyncDir = originalPublish, originalSync })
	maintainer := newMaintainerForTest(t, catalog, layout, DefaultLimits())

	loose, err := NewLooseStore(layout)
	require.NoError(t, err)
	refuse := func(string, string) error { return fs.ErrPermission }

	publishLooseFile = refuse
	stats, err := maintainer.SweepOrphans(t.Context())
	require.ErrorIs(t, err, fs.ErrPermission)
	assert.Equal(t, 1, stats.LooseOrphansDeferred)
	require.FileExists(t, claim)
	require.FileExists(t, orphanClaim)

	// A compressed copy serves the content, so nothing is lost.
	publishLooseFile = originalPublish
	_, err = loose.WriteBytes(t.Context(), content, WriteOptions{
		Durability: AtomicPublication, Dedup: VerifyFullHash, Compression: LooseCompressionOptions{Enabled: true},
	})
	require.NoError(t, err)
	require.FileExists(t, layout.CompressedLoosePath(hash))
	publishLooseFile = refuse
	_, err = maintainer.SweepOrphans(t.Context())
	require.NoError(t, err)
	require.FileExists(t, claim)

	// The set-aside name stays until the restored one is on disk.
	publishLooseFile = os.Link
	pack.SyncDir = func(string) error { return errors.New("disk error") }
	_, err = maintainer.SweepOrphans(t.Context())
	require.NoError(t, err)
	assert.FileExists(t, path)
	assert.FileExists(t, claim)
}
