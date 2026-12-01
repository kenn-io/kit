package packstore

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// interruptedSource signals after the writer has copied its first 64 KiB.
type interruptedSource struct{ remaining int }

func (s *interruptedSource) Read(p []byte) (int, error) {
	if s.remaining > 0 {
		n := min(len(p), s.remaining)
		clear(p[:n])
		s.remaining -= n
		return n, nil
	}
	fmt.Fprintln(os.Stdout, "ready")
	_, err := io.Copy(io.Discard, os.Stdin)
	return 0, err
}

func TestStagingSweepInterruptedWrite(t *testing.T) {
	if root := os.Getenv("KIT_STAGING_CHILD_ROOT"); root != "" {
		mode := os.Getenv("KIT_STAGING_CHILD_MODE")
		opts := LayoutOptions{Staging: StagingStoreDirectory, StagingDir: mode}
		if mode == "same" {
			opts = LayoutOptions{Staging: StagingSameDirectory}
		}
		layout, err := NewLayout(root, opts)
		require.NoError(t, err)
		source := &interruptedSource{remaining: 64 << 10}
		hash := hashForTest(bytes.Repeat([]byte{0}, 128<<10))
		if os.Getenv("KIT_STAGING_CHILD_API") == "backend" {
			backend, err := NewFilesystemBackend(layout, FilesystemBackendOptions{})
			require.NoError(t, err)
			require.NoError(t, backend.ReplaceOwnership(t.Context(), Ownership{Format: OwnershipFormatV1, Vault: "test-vault", Store: "test-store", Epoch: "epoch-1"}, nil))
			_, err = backend.PublishLoose(t.Context(), hash, source, PublishOptions{})
			require.NoError(t, err)
		} else {
			loose, err := NewLooseStore(layout)
			require.NoError(t, err)
			if os.Getenv("KIT_STAGING_CHILD_API") == "repair" {
				_, err = loose.Repair(t.Context(), source, LooseIdentity{Hash: hash, Size: 128 << 10}, RepairOptions{Durability: AtomicPublication})
			} else {
				_, err = loose.Write(t.Context(), source, WriteOptions{ExpectedHash: hash, Durability: AtomicPublication, Dedup: VerifyFullHash})
			}
			require.NoError(t, err)
		}
		return
	}
	for _, mode := range []string{"same", "tmp", "."} {
		for _, api := range []string{"loose", "backend", "repair"} {
			t.Run(mode+"/"+api, func(t *testing.T) {
				root := t.TempDir()
				opts := LayoutOptions{Staging: StagingStoreDirectory, StagingDir: mode}
				if mode == "same" {
					opts = LayoutOptions{Staging: StagingSameDirectory}
				}
				layout, err := NewLayout(root, opts)
				require.NoError(t, err)
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStagingSweepInterruptedWrite$")
				cmd.Env = append(os.Environ(), "KIT_STAGING_CHILD_ROOT="+root, "KIT_STAGING_CHILD_MODE="+mode, "KIT_STAGING_CHILD_API="+api)
				stdout, err := cmd.StdoutPipe()
				require.NoError(t, err)
				stdin, err := cmd.StdinPipe()
				require.NoError(t, err)
				cmd.Stderr = os.Stderr
				require.NoError(t, cmd.Start())
				defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait(); _ = stdin.Close() }()
				line, err := bufio.NewReader(stdout).ReadString('\n')
				require.NoError(t, err)
				require.Equal(t, "ready\n", line)
				require.NoError(t, cmd.Process.Kill())
				_ = cmd.Wait()
				stagingDir := filepath.Join(root, mode)
				if mode == "same" {
					hash := hashForTest(bytes.Repeat([]byte{0}, 128<<10))
					stagingDir = layout.LooseStagingDir(hash)
				}
				prefix := looseWritePrefix
				if api == "repair" {
					prefix = looseStagingPrefix
				}
				paths, err := filepath.Glob(filepath.Join(stagingDir, prefix+"*"))
				require.NoError(t, err)
				require.Len(t, paths, 1)
				maintainer := newMaintainerForTest(t, newMaintenanceCatalog(), layout, DefaultLimits())
				coordinator := NewCoordinator()
				lease, err := coordinator.AcquireMaintenance(t.Context())
				require.NoError(t, err)
				stats, err := SweepLooseStaging(t.Context(), layout, lease)
				require.NoError(t, err)
				require.NoError(t, lease.Release())
				if api == "repair" {
					assert.FileExists(t, paths[0])
					assert.Equal(t, StagingSweepStats{}, stats)
					result, sweepErr := maintainer.SweepOrphans(t.Context())
					require.NoError(t, sweepErr)
					stats = result.Staging
				}
				assert.Equal(t, StagingSweepStats{FilesRemoved: 1, BytesRemoved: 64 << 10}, stats)
			})
		}
	}
}

func TestSweepStagingPreservesOtherFilesAndWaitsForWriter(t *testing.T) {
	layout, err := NewLayout(t.TempDir(), LayoutOptions{Staging: StagingSameDirectory})
	require.NoError(t, err)
	shard := filepath.Join(layout.Root(), "ab")
	require.NoError(t, os.MkdirAll(shard, 0o700))
	staging := filepath.Join(shard, ".write-partial")
	retained := filepath.Join(shard, ".staging-retained")
	require.NoError(t, os.WriteFile(retained, []byte("repair"), 0o600))
	other := filepath.Join(shard, ".other")
	require.NoError(t, os.WriteFile(staging, []byte("partial"), 0o600))
	require.NoError(t, os.WriteFile(other, []byte("keep"), 0o600))
	synctest.Test(t, func(t *testing.T) {
		coordinator := NewCoordinator()
		write, err := coordinator.AcquireMutation(t.Context())
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		_, err = coordinator.AcquireMaintenance(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.FileExists(t, staging)
		require.NoError(t, write.Release())
		lease, err := coordinator.AcquireMaintenance(t.Context())
		require.NoError(t, err)
		stats, err := SweepLooseStaging(t.Context(), layout, lease)
		require.NoError(t, err)
		require.NoError(t, lease.Release())
		assert.Equal(t, StagingSweepStats{FilesRemoved: 1, BytesRemoved: 7}, stats)
		assert.FileExists(t, retained)
		assert.FileExists(t, other)
	})
}

func TestSweepStagingOnlyScansSelectedLayout(t *testing.T) {
	for _, tt := range []struct {
		name    string
		opts    LayoutOptions
		removed string
	}{
		{"same", LayoutOptions{Staging: StagingSameDirectory}, "ab"},
		{"store", LayoutOptions{Staging: StagingStoreDirectory, StagingDir: "xy"}, "xy"},
		{"root", LayoutOptions{Staging: StagingStoreDirectory, StagingDir: "."}, "."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			layout, err := NewLayout(t.TempDir(), tt.opts)
			require.NoError(t, err)
			for _, dir := range []string{".", "ab", "xy", "AF", "pa"} {
				path := filepath.Join(layout.Root(), dir, ".write-test")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(layout.Root(), dir, ".staging-test"), []byte("y"), 0o600))
			}
			coordinator := NewCoordinator()
			lease, err := coordinator.AcquireMaintenance(t.Context())
			require.NoError(t, err)
			stats, err := SweepLooseStaging(t.Context(), layout, lease)
			require.NoError(t, err)
			require.NoError(t, lease.Release())
			assert.Equal(t, StagingSweepStats{FilesRemoved: 1, BytesRemoved: 1}, stats)
			maintainer := newMaintainerForTest(t, newMaintenanceCatalog(), layout, DefaultLimits())
			result, err := maintainer.SweepOrphans(t.Context())
			require.NoError(t, err)
			assert.Equal(t, StagingSweepStats{FilesRemoved: 1, BytesRemoved: 1}, result.Staging)
			for _, dir := range []string{".", "ab", "xy", "AF", "pa"} {
				path := filepath.Join(layout.Root(), dir, ".write-test")
				legacy := filepath.Join(layout.Root(), dir, ".staging-test")
				if dir == tt.removed {
					assert.NoFileExists(t, path)
					assert.NoFileExists(t, legacy)
				} else {
					assert.FileExists(t, path)
					assert.FileExists(t, legacy)
				}
			}
		})
	}
}

func TestSweepLooseStagingLease(t *testing.T) {
	layout, err := NewLayout(t.TempDir(), LayoutOptions{Staging: StagingStoreDirectory, StagingDir: "."})
	require.NoError(t, err)
	path := filepath.Join(layout.Root(), ".write-partial")
	require.NoError(t, os.WriteFile(path, []byte("data"), 0o600))
	coordinator := NewCoordinator()
	mutation, err := coordinator.AcquireMutation(t.Context())
	require.NoError(t, err)
	_, err = SweepLooseStaging(t.Context(), layout, mutation)
	require.ErrorIs(t, err, ErrWrongLeaseKind)
	require.NoError(t, mutation.Release())
	lease, err := coordinator.AcquireMaintenance(t.Context())
	require.NoError(t, err)
	stats, err := SweepLooseStaging(t.Context(), layout, lease)
	require.NoError(t, err)
	assert.Equal(t, StagingSweepStats{FilesRemoved: 1, BytesRemoved: 4}, stats)
	require.NoError(t, lease.Release())
	_, err = SweepLooseStaging(t.Context(), layout, lease)
	require.ErrorIs(t, err, ErrLeaseReleased)
}

func TestMaintenanceSweepsLegacyStaging(t *testing.T) {
	for _, method := range []string{"pack", "orphans"} {
		for _, complete := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/complete=%t", method, complete), func(t *testing.T) {
				layout := layoutForStoreTest(t)
				catalog := newMaintenanceCatalog()
				live := []byte("verified repair copy")
				hash := writeMaintenanceLoose(t, layout, live)
				catalog.addLoose(hash, layout.LoosePath(hash))
				catalog.referencesComplete = complete
				dir := filepath.Join(layout.Root(), "tmp")
				require.NoError(t, os.MkdirAll(dir, 0o700))
				kept := filepath.Join(dir, ".staging-repair")
				partial := filepath.Join(dir, ".staging-partial")
				require.NoError(t, os.WriteFile(kept, live, 0o600))
				require.NoError(t, os.WriteFile(partial, []byte("partial"), 0o600))
				maintainer := newMaintainerForTest(t, catalog, layout, DefaultLimits())
				var stats StagingSweepStats
				if method == "pack" {
					result, err := maintainer.Pack(t.Context(), PackOptions{})
					require.NoError(t, err)
					stats = result.Staging
				} else {
					result, err := maintainer.SweepOrphans(t.Context())
					require.NoError(t, err)
					stats = result.Staging
				}
				assert.FileExists(t, kept)
				if complete {
					assert.NoFileExists(t, partial)
					assert.Equal(t, StagingSweepStats{FilesRemoved: 1, BytesRemoved: 7}, stats)
				} else {
					assert.FileExists(t, partial)
				}
			})
		}
	}
}

func TestMaintenancePreservesCompressedRepairStaging(t *testing.T) {
	layout := layoutForStoreTest(t)
	content := bytes.Repeat([]byte("verified repair content"), 1024)
	store, err := NewLooseStore(layout)
	require.NoError(t, err)
	written, err := store.WriteBytes(t.Context(), content, WriteOptions{Durability: AtomicPublication, Dedup: VerifyFullHash, Compression: LooseCompressionOptions{Enabled: true}})
	require.NoError(t, err)
	require.Equal(t, LooseEncodingZstd, written.Encoding)
	catalog := newMaintenanceCatalog()
	catalog.addLoose(written.Hash, written.Path)
	dir := filepath.Join(layout.Root(), "tmp")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	kept := filepath.Join(dir, ".staging-compressed-repair")
	data, err := os.ReadFile(written.Path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(kept, data, 0o600))
	partial := filepath.Join(dir, ".staging-compressed-partial")
	require.Greater(t, len(data), compressedLooseHeaderSize+1)
	require.NoError(t, os.WriteFile(partial, data[:len(data)-1], 0o600))
	maintainer := newMaintainerForTest(t, catalog, layout, DefaultLimits())

	stats, err := maintainer.SweepOrphans(t.Context())

	require.NoError(t, err)
	assert.Equal(t, StagingSweepStats{FilesRemoved: 1, BytesRemoved: int64(len(data) - 1)}, stats.Staging)
	assert.FileExists(t, kept)
	assert.NoFileExists(t, partial)
}
