package packstore

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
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
		opts := LayoutOptions{Staging: StagingSameDirectory}
		if os.Getenv("KIT_STAGING_CHILD_LAYOUT") == "store" {
			opts = LayoutOptions{Staging: StagingStoreDirectory, StagingDir: "tmp"}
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
			_, err = loose.Write(t.Context(), source, WriteOptions{ExpectedHash: hash, Durability: AtomicPublication, Dedup: VerifyFullHash})
			require.NoError(t, err)
		}
		return
	}
	for _, api := range []string{"loose", "backend"} {
		for _, mode := range []string{"same", "store"} {
			t.Run(api+"/"+mode, func(t *testing.T) {
				root := t.TempDir()
				opts := LayoutOptions{Staging: StagingSameDirectory}
				if mode == "store" {
					opts = LayoutOptions{Staging: StagingStoreDirectory, StagingDir: "tmp"}
				}
				layout, err := NewLayout(root, opts)
				require.NoError(t, err)
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStagingSweepInterruptedWrite$")
				cmd.Env = append(os.Environ(), "KIT_STAGING_CHILD_ROOT="+root, "KIT_STAGING_CHILD_API="+api, "KIT_STAGING_CHILD_LAYOUT="+mode)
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
				hash := hashForTest(bytes.Repeat([]byte{0}, 128<<10))
				stagingDir := layout.LooseStagingDir(hash)
				paths, err := filepath.Glob(filepath.Join(stagingDir, looseWritePrefix+"*"))
				require.NoError(t, err)
				require.Len(t, paths, 1)
				coordinator := NewCoordinator()
				lease, err := coordinator.AcquireMaintenance(t.Context())
				require.NoError(t, err)
				stats, err := SweepLooseStaging(t.Context(), layout, lease)
				require.NoError(t, err)
				require.NoError(t, lease.Release())
				assert.Equal(t, StagingSweepStats{FilesRemoved: 1, BytesRemoved: 64 << 10}, stats)
			})
		}
	}
}

func TestLooseRepairRetainsVerifiedStagingOnPublicationFailure(t *testing.T) {
	for _, mode := range []string{"rename", "link fallback"} {
		t.Run(mode, func(t *testing.T) {
			store := newLooseStoreForTest(t, StagingStoreDirectory)
			original, originalPublish := renameLooseRepairRecoveryFile, publishLooseRepairFile
			t.Cleanup(func() { renameLooseRepairRecoveryFile, publishLooseRepairFile = original, originalPublish })
			if mode == "link fallback" {
				renameLooseRepairRecoveryFile = func(_, _ string) error { return errors.ErrUnsupported }
			}
			content := []byte("verified repair content")
			hash := hashForTest(content)
			publishErr := errors.New("publication failed")
			var staging string
			publishLooseRepairFile = func(path, _ string, _ fs.FileInfo) (looseRepairPublishResult, error) {
				staging = path
				assert.Contains(t, filepath.Base(path), looseStagingPrefix)
				assert.Empty(t, matchingFiles(t, filepath.Dir(path), looseWritePrefix))
				return looseRepairPublishResult{}, publishErr
			}
			_, err := store.Repair(t.Context(), bytes.NewReader(content), LooseIdentity{Hash: hash, Size: int64(len(content))}, RepairOptions{Durability: AtomicPublication})
			require.ErrorIs(t, err, publishErr)
			require.NotEmpty(t, staging)
			assert.Equal(t, content, mustReadFile(t, staging))
		})
	}
}

func TestRepairStopsBeforePublicationWhenVerifiedStagingSyncFails(t *testing.T) {
	content := []byte("verified repair sync failure")
	store := newLooseStoreForTest(t, StagingStoreDirectory)
	originalSync, originalPublish := syncLooseStagingDir, publishLooseRepairFile
	t.Cleanup(func() { syncLooseStagingDir, publishLooseRepairFile = originalSync, originalPublish })
	syncErr := errors.New("staging sync failed")
	syncLooseStagingDir = func(string) error { return syncErr }
	called := false
	publishLooseRepairFile = func(_, _ string, _ fs.FileInfo) (looseRepairPublishResult, error) {
		called = true
		return looseRepairPublishResult{}, nil
	}
	result, err := store.Repair(t.Context(), bytes.NewReader(content), LooseIdentity{Hash: hashForTest(content), Size: int64(len(content))}, RepairOptions{Durability: DurablePublication})
	require.ErrorIs(t, err, syncErr)
	assert.False(t, called)
	assert.False(t, result.Created)
	files := matchingFiles(t, store.layout.LooseStagingDir(hashForTest(content)), looseStagingPrefix)
	require.Len(t, files, 1)
	assert.Equal(t, content, mustReadFile(t, files[0]))
}

func TestFilesystemRepairRetainsVerifiedStagingOnFailure(t *testing.T) {
	for _, mode := range []string{"sync", "publication"} {
		t.Run(mode, func(t *testing.T) {
			backend := attachedFilesystemBackend(t, "archive", "epoch-1")
			content := []byte("verified backend repair")
			hash := hashForTest(content)
			syncErr := errors.New("staging sync failed")
			original := syncFilesystemRootDir
			t.Cleanup(func() { syncFilesystemRootDir = original })
			blocked := false
			syncFilesystemRootDir = func(dir *os.Root) error {
				files, err := filepath.Glob(filepath.Join(dir.Name(), looseStagingPrefix+"*"))
				if err == nil && len(files) > 0 {
					if mode == "sync" {
						return syncErr
					}
					if !blocked {
						// A directory created after validation makes publication fail.
						require.NoError(t, os.Mkdir(backend.Layout().LoosePath(hash), 0o700))
						blocked = true
					}
				}
				return original(dir)
			}
			_, err := backend.RepairLoose(t.Context(), hash, bytes.NewReader(content), PublishOptions{Durability: DurablePublication, SizeKnown: true, ExpectedSize: int64(len(content))})
			if mode == "sync" {
				require.ErrorIs(t, err, syncErr)
			} else {
				require.Error(t, err)
			}
			files := matchingFiles(t, backend.Layout().LooseStagingDir(hash), looseStagingPrefix)
			require.Len(t, files, 1)
			assert.Equal(t, content, mustReadFile(t, files[0]))
		})
	}
}

func TestFilesystemRepairWithoutHardLinks(t *testing.T) {
	for _, mode := range []string{"repair", "restore"} {
		t.Run(mode, func(t *testing.T) {
			original := linkRootLooseRepair
			var collision string
			linkRootLooseRepair = func(dir *os.Root, _, name string) error {
				collision = filepath.Join(dir.Name(), name)
				require.NoError(t, dir.WriteFile(name, []byte("earlier recovery"), 0o600))
				return errors.ErrUnsupported
			}
			t.Cleanup(func() { linkRootLooseRepair = original })
			content := []byte("repair on a filesystem without hard links")
			hash := hashForTest(content)
			backend := attachedFilesystemBackend(t, "archive", "epoch-1")
			path := backend.Layout().LoosePath(hash)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte("corrupt"), 0o600))
			originalSync := syncFilesystemRootDir
			t.Cleanup(func() { syncFilesystemRootDir = originalSync })
			preserved := false
			syncFilesystemRootDir = func(dir *os.Root) error {
				files := matchingFiles(t, dir.Name(), looseStagingPrefix)
				for _, file := range files {
					if file != collision && bytes.Equal(content, mustReadFile(t, file)) {
						preserved = true
					}
				}
				return originalSync(dir)
			}
			if mode == "repair" {
				_, err := backend.RepairLoose(t.Context(), hash, bytes.NewReader(content), PublishOptions{Durability: DurablePublication, ExpectedSize: int64(len(content)), SizeKnown: true})
				require.NoError(t, err)
			} else {
				root, err := os.OpenRoot(backend.Layout().Root())
				require.NoError(t, err)
				defer func() { assert.NoError(t, root.Close()) }()
				_, err = RestoreLoose(t.Context(), root, hash, bytes.NewReader(content), WriteOptions{Durability: DurablePublication, Dedup: VerifyFullHash, ExpectedHash: hash, ExpectedSize: int64(len(content)), SizeKnown: true})
				require.NoError(t, err)
			}
			assert.True(t, preserved)
			require.NotEmpty(t, collision)
			assert.Equal(t, []byte("earlier recovery"), mustReadFile(t, collision))
			assert.Equal(t, content, mustReadFile(t, path))
		})
	}
}

func TestSweepStagingScansBothLayouts(t *testing.T) {
	for _, tt := range []struct {
		name     string
		opts     LayoutOptions
		storeDir string
	}{
		{"same", LayoutOptions{Staging: StagingSameDirectory}, ""},
		{"store", LayoutOptions{Staging: StagingStoreDirectory, StagingDir: "xy"}, "xy"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			layout, err := NewLayout(t.TempDir(), tt.opts)
			require.NoError(t, err)
			for _, dir := range []string{".", "ab", "xy", "AF"} {
				path := filepath.Join(layout.Root(), dir, ".write-test")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(layout.Root(), dir, ".staging-test"), []byte("y"), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(layout.Root(), dir, ".other"), []byte("keep"), 0o600))
			}
			coordinator := NewCoordinator()
			lease, err := coordinator.AcquireMaintenance(t.Context())
			require.NoError(t, err)
			stats, err := SweepLooseStaging(t.Context(), layout, lease)
			require.NoError(t, err)
			require.NoError(t, lease.Release())
			removed := 2
			if tt.storeDir != "" {
				removed++
			}
			assert.Equal(t, StagingSweepStats{FilesRemoved: removed, BytesRemoved: int64(removed)}, stats)
			for _, dir := range []string{".", "ab", "xy", "AF"} {
				path := filepath.Join(layout.Root(), dir, ".write-test")
				legacy := filepath.Join(layout.Root(), dir, ".staging-test")
				if dir == "." || dir == "ab" || dir == tt.storeDir {
					assert.NoFileExists(t, path)
				} else {
					assert.FileExists(t, path)
				}
				assert.FileExists(t, legacy)
				assert.FileExists(t, filepath.Join(layout.Root(), dir, ".other"))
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
	assert.FileExists(t, path)
	require.NoError(t, mutation.Release())
}

func TestSweepLooseStagingRejectsFileAsRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(root, []byte("not a directory"), 0o600))
	layout, err := NewLayout(root, LayoutOptions{Staging: StagingStoreDirectory, StagingDir: "."})
	require.NoError(t, err)
	coordinator := NewCoordinator()
	lease, err := coordinator.AcquireMaintenance(t.Context())
	require.NoError(t, err)
	defer func() { assert.NoError(t, lease.Release()) }()
	_, err = SweepLooseStaging(t.Context(), layout, lease)
	require.Error(t, err)
	require.NotErrorIs(t, err, fs.ErrNotExist)
}

func TestLegacyStagingClassification(t *testing.T) {
	layout := layoutForStoreTest(t)
	live := bytes.Repeat([]byte("verified repair copy"), 1024)
	written := hashForTest(live)
	dir := filepath.Join(layout.Root(), "tmp")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	kept := filepath.Join(dir, ".staging-repair")
	require.NoError(t, os.WriteFile(kept, live, 0o600))
	compressedStore := newLooseStoreForTest(t, StagingStoreDirectory)
	compressed, err := compressedStore.WriteBytes(t.Context(), live, WriteOptions{Durability: AtomicPublication, Dedup: VerifyFullHash, Compression: LooseCompressionOptions{Enabled: true}})
	require.NoError(t, err)
	require.Equal(t, LooseEncodingZstd, compressed.Encoding)
	data, err := os.ReadFile(compressed.Path)
	require.NoError(t, err)
	require.Greater(t, len(data), compressedLooseHeaderSize+1)
	compressedKept := filepath.Join(dir, ".staging-compressed")
	partial := filepath.Join(dir, ".staging-partial")
	require.NoError(t, os.WriteFile(compressedKept, data, 0o600))
	require.NoError(t, os.WriteFile(partial, data[:len(data)-1], 0o600))
	orphan, err := compressedStore.WriteBytes(t.Context(), bytes.Repeat([]byte("unreferenced compressed content"), 1024), WriteOptions{Durability: AtomicPublication, Dedup: VerifyFullHash, Compression: LooseCompressionOptions{Enabled: true}})
	require.NoError(t, err)
	require.Equal(t, LooseEncodingZstd, orphan.Encoding)
	orphanData, err := os.ReadFile(orphan.Path)
	require.NoError(t, err)
	orphanPath := filepath.Join(dir, ".staging-orphan")
	require.NoError(t, os.WriteFile(orphanPath, orphanData, 0o600))
	header := encodeCompressedLooseHeader(1)
	header[4]++
	future := filepath.Join(dir, ".staging-future")
	require.NoError(t, os.WriteFile(future, header[:], 0o600))
	stats, err := sweepLooseStaging(t.Context(), layout, map[Hash]Reference{written: {}})
	require.NoError(t, err)
	assert.Equal(t, StagingSweepStats{FilesRemoved: 2, BytesRemoved: int64(len(data) - 1 + len(orphanData))}, stats)
	assert.FileExists(t, kept)
	assert.FileExists(t, compressedKept)
	assert.FileExists(t, future)
	assert.NoFileExists(t, partial)
	assert.NoFileExists(t, orphanPath)
}

func TestMaintenanceSweepsStaging(t *testing.T) {
	for _, method := range []string{"pack", "orphans"} {
		for _, complete := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/complete=%t", method, complete), func(t *testing.T) {
				layout := layoutForStoreTest(t)
				catalog := newMaintenanceCatalog()
				catalog.referencesComplete = complete
				dir := filepath.Join(layout.Root(), "tmp")
				require.NoError(t, os.MkdirAll(dir, 0o700))
				write := filepath.Join(dir, ".write-partial")
				legacy := filepath.Join(dir, ".staging-partial")
				require.NoError(t, os.WriteFile(write, []byte("write"), 0o600))
				require.NoError(t, os.WriteFile(legacy, []byte("partial"), 0o600))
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
				assert.NoFileExists(t, write)
				if complete {
					assert.NoFileExists(t, legacy)
					assert.Equal(t, StagingSweepStats{FilesRemoved: 2, BytesRemoved: 12}, stats)
				} else {
					assert.FileExists(t, legacy)
					assert.Equal(t, StagingSweepStats{FilesRemoved: 1, BytesRemoved: 5}, stats)
				}
			})
		}
	}
}

func TestPackProgressBeforeLegacyStagingCancellation(t *testing.T) {
	layout := layoutForStoreTest(t)
	catalog := newMaintenanceCatalog()
	content := []byte("loose content to pack")
	hash := writeMaintenanceLoose(t, layout, content)
	catalog.addLoose(hash, layout.LoosePath(hash))
	stagingDir := filepath.Join(layout.Root(), "tmp")
	require.NoError(t, os.MkdirAll(stagingDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(stagingDir, ".write-partial"), []byte("write"), 0o600))
	store := newLooseStoreForTest(t, StagingStoreDirectory)
	staged, err := store.WriteBytes(t.Context(), bytes.Repeat([]byte("legacy data"), 8192), WriteOptions{Durability: AtomicPublication, Dedup: VerifyFullHash, Compression: LooseCompressionOptions{Enabled: true}})
	require.NoError(t, err)
	require.Equal(t, LooseEncodingZstd, staged.Encoding)
	data := mustReadFile(t, staged.Path)
	require.NoError(t, os.WriteFile(filepath.Join(layout.Root(), ".staging-a"), []byte("x"), 0o600))
	legacy := filepath.Join(stagingDir, ".staging-z")
	require.NoError(t, os.WriteFile(legacy, data, 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	original := newLooseZstdReader
	t.Cleanup(func() { newLooseZstdReader = original })
	newLooseZstdReader = func(src io.Reader) (looseZstdReader, error) {
		reader, err := original(src)
		cancel()
		return reader, err
	}
	maintainer := newMaintainerForTest(t, catalog, layout, DefaultLimits())
	stats, err := maintainer.Pack(ctx, PackOptions{})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, stats.BlobsPacked)
	assert.Equal(t, StagingSweepStats{FilesRemoved: 2, BytesRemoved: 6}, stats.Staging)
	assert.FileExists(t, legacy)
	got, _ := readStoreTest(t, maintainer.store, hash)
	assert.Equal(t, content, got)
}

func TestSweepOrphansReclaimsCanonicalBeforeLegacyStaging(t *testing.T) {
	layout := layoutForStoreTest(t)
	orphan := writeMaintenanceLoose(t, layout, []byte("orphan"))
	dir := filepath.Join(layout.Root(), "tmp")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	legacy := filepath.Join(dir, ".staging-partial")
	require.NoError(t, os.WriteFile(legacy, []byte("partial"), 0o600))
	maintainer := newMaintainerForTest(t, newMaintenanceCatalog(), layout, DefaultLimits())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	maintainer.openIdentityPin = func(path string) (identityPin, os.FileInfo, error) {
		cancel()
		return openLooseIdentityPin(path)
	}
	stats, err := maintainer.SweepOrphans(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, stats.LooseOrphansRemoved)
	assert.NoFileExists(t, layout.LoosePath(orphan))
	assert.FileExists(t, legacy)
}
