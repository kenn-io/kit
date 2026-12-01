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
			if os.Getenv("KIT_STAGING_CHILD_API") == "repair" {
				_, err = loose.Repair(t.Context(), source, LooseIdentity{Hash: hash, Size: 128 << 10}, RepairOptions{Durability: AtomicPublication})
			} else {
				_, err = loose.Write(t.Context(), source, WriteOptions{ExpectedHash: hash, Durability: AtomicPublication, Dedup: VerifyFullHash})
			}
			require.NoError(t, err)
		}
		return
	}
	for _, api := range []string{"loose", "backend", "repair"} {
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

func TestRepairStagingSurvivesCrashBeforePublication(t *testing.T) {
	content := []byte("verified repair survives a crash")
	if root := os.Getenv("KIT_REPAIR_CRASH_ROOT"); root != "" {
		layout, err := NewLayout(root, LayoutOptions{Staging: StagingStoreDirectory, StagingDir: "tmp"})
		require.NoError(t, err)
		if os.Getenv("KIT_REPAIR_CRASH_BACKEND") != "" {
			backend, err := NewFilesystemBackend(layout, FilesystemBackendOptions{})
			require.NoError(t, err)
			require.NoError(t, backend.ReplaceOwnership(t.Context(), Ownership{Format: OwnershipFormatV1, Vault: "test-vault", Store: "test-store", Epoch: "epoch-1"}, nil))
			originalSync := syncFilesystemRootDir
			syncFilesystemRootDir = func(dir *os.Root) error {
				files, globErr := filepath.Glob(filepath.Join(root, "tmp", looseStagingPrefix+"*"))
				if globErr == nil && len(files) > 0 {
					fmt.Fprintln(os.Stdout, "ready")
					_, _ = io.Copy(io.Discard, os.Stdin)
				}
				return originalSync(dir)
			}
			_, err = backend.RepairLoose(t.Context(), hashForTest(content), bytes.NewReader(content), PublishOptions{Durability: DurablePublication, SizeKnown: true, ExpectedSize: int64(len(content))})
			require.NoError(t, err)
			return
		}
		store, err := NewLooseStore(layout)
		require.NoError(t, err)
		publishLooseRepairFile = func(_, _ string, _ fs.FileInfo) (looseRepairPublishResult, error) {
			fmt.Fprintln(os.Stdout, "ready")
			_, _ = io.Copy(io.Discard, os.Stdin)
			return looseRepairPublishResult{}, nil
		}
		_, err = store.Repair(t.Context(), bytes.NewReader(content), LooseIdentity{Hash: hashForTest(content), Size: int64(len(content))}, RepairOptions{Durability: AtomicPublication})
		require.NoError(t, err)
		return
	}
	for _, api := range []string{"store", "backend"} {
		t.Run(api, func(t *testing.T) {
			root := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRepairStagingSurvivesCrashBeforePublication$")
			cmd.Env = append(os.Environ(), "KIT_REPAIR_CRASH_ROOT="+root)
			if api == "backend" {
				cmd.Env = append(cmd.Env, "KIT_REPAIR_CRASH_BACKEND=1")
			}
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
			dir := filepath.Join(root, "tmp")
			paths, err := filepath.Glob(filepath.Join(dir, looseStagingPrefix+"*"))
			require.NoError(t, err)
			require.Len(t, paths, 1)
			assert.Equal(t, content, mustReadFile(t, paths[0]))
			writes, err := filepath.Glob(filepath.Join(dir, looseWritePrefix+"*"))
			require.NoError(t, err)
			assert.Empty(t, writes)
			layout, err := NewLayout(root, LayoutOptions{Staging: StagingStoreDirectory, StagingDir: "tmp"})
			require.NoError(t, err)
			stats, err := sweepLooseStaging(t.Context(), layout, map[Hash]Reference{hashForTest(content): {}})
			require.NoError(t, err)
			assert.Zero(t, stats.FilesRemoved)
			assert.FileExists(t, paths[0])
		})
	}
}

func TestLooseRepairUnsupportedRecoveryRename(t *testing.T) {
	store := newLooseStoreForTest(t, StagingStoreDirectory)
	original, originalPublish := renameLooseRepairRecoveryFile, publishLooseRepairFile
	renameLooseRepairRecoveryFile = func(_, _ string) error { return errors.ErrUnsupported }
	t.Cleanup(func() { renameLooseRepairRecoveryFile, publishLooseRepairFile = original, originalPublish })
	content := []byte("repair without exclusive rename")
	hash := hashForTest(content)
	publishErr := errors.New("publication failed")
	var staging string
	publishLooseRepairFile = func(path, _ string, _ fs.FileInfo) (looseRepairPublishResult, error) {
		staging = path
		assert.Contains(t, filepath.Base(path), looseStagingPrefix)
		assert.Equal(t, content, mustReadFile(t, path))
		assert.Empty(t, matchingFiles(t, filepath.Dir(path), looseWritePrefix))
		return looseRepairPublishResult{}, publishErr
	}
	_, err := store.Repair(t.Context(), bytes.NewReader(content), LooseIdentity{Hash: hash, Size: int64(len(content))}, RepairOptions{Durability: AtomicPublication})
	require.ErrorIs(t, err, publishErr)
	require.NotEmpty(t, staging)
	assert.Equal(t, content, mustReadFile(t, staging))
	publishLooseRepairFile = originalPublish
	result, err := store.Repair(t.Context(), bytes.NewReader(content), LooseIdentity{Hash: hash, Size: int64(len(content))}, RepairOptions{Durability: AtomicPublication})
	require.NoError(t, err)
	assert.Equal(t, content, mustReadFile(t, result.Path))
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

func TestFilesystemRepairRetainsVerifiedStagingOnSyncFailure(t *testing.T) {
	backend := attachedFilesystemBackend(t, "archive", "epoch-1")
	content := []byte("verified backend repair sync failure")
	syncErr := errors.New("staging sync failed")
	original := syncFilesystemRootDir
	t.Cleanup(func() { syncFilesystemRootDir = original })
	syncFilesystemRootDir = func(dir *os.Root) error {
		files, err := filepath.Glob(filepath.Join(dir.Name(), looseStagingPrefix+"*"))
		if err == nil && len(files) > 0 {
			return syncErr
		}
		return original(dir)
	}
	hash := hashForTest(content)
	_, err := backend.RepairLoose(t.Context(), hash, bytes.NewReader(content), PublishOptions{Durability: DurablePublication, SizeKnown: true, ExpectedSize: int64(len(content))})
	require.ErrorIs(t, err, syncErr)
	files := matchingFiles(t, backend.Layout().LooseStagingDir(hash), looseStagingPrefix)
	require.Len(t, files, 1)
	assert.Equal(t, content, mustReadFile(t, files[0]))
}

func TestFilesystemRepairRetainsVerifiedStagingOnPublicationFailure(t *testing.T) {
	backend := attachedFilesystemBackend(t, "archive", "epoch-1")
	content := []byte("verified backend repair publication failure")
	hash := hashForTest(content)
	original := syncFilesystemRootDir
	t.Cleanup(func() { syncFilesystemRootDir = original })
	blocked := false
	syncFilesystemRootDir = func(dir *os.Root) error {
		files, err := filepath.Glob(filepath.Join(dir.Name(), looseStagingPrefix+"*"))
		if err == nil && len(files) > 0 && !blocked {
			require.NoError(t, os.Mkdir(backend.Layout().LoosePath(hash), 0o700))
			blocked = true
		}
		return original(dir)
	}
	_, err := backend.RepairLoose(t.Context(), hash, bytes.NewReader(content), PublishOptions{Durability: DurablePublication, SizeKnown: true, ExpectedSize: int64(len(content))})
	require.Error(t, err)
	files := matchingFiles(t, backend.Layout().LooseStagingDir(hash), looseStagingPrefix)
	require.Len(t, files, 1)
	assert.Equal(t, content, mustReadFile(t, files[0]))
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
			assert.Equal(t, StagingSweepStats{FilesRemoved: 1, BytesRemoved: 1}, stats)
			for _, dir := range []string{".", "ab", "xy", "AF"} {
				path := filepath.Join(layout.Root(), dir, ".write-test")
				legacy := filepath.Join(layout.Root(), dir, ".staging-test")
				if dir == tt.removed {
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

func TestSweepLooseStagingReportsUnreadableRoot(t *testing.T) {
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
}

func TestMaintenanceSweepsLegacyStaging(t *testing.T) {
	for _, method := range []string{"pack", "orphans"} {
		compressed := method == "orphans"
		t.Run(method, func(t *testing.T) {
			layout := layoutForStoreTest(t)
			catalog := newMaintenanceCatalog()
			live := bytes.Repeat([]byte("verified repair copy"), 1024)
			store, err := NewLooseStore(layout)
			require.NoError(t, err)
			written, err := store.WriteBytes(t.Context(), live, WriteOptions{Durability: AtomicPublication, Dedup: VerifyFullHash, Compression: LooseCompressionOptions{Enabled: compressed}})
			require.NoError(t, err)
			if compressed {
				require.Equal(t, LooseEncodingZstd, written.Encoding)
			}
			catalog.addLoose(written.Hash, written.Path)
			dir := filepath.Join(layout.Root(), "tmp")
			require.NoError(t, os.MkdirAll(dir, 0o700))
			kept := filepath.Join(dir, ".staging-repair")
			partial := filepath.Join(dir, ".staging-partial")
			data, err := os.ReadFile(written.Path)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(kept, data, 0o600))
			partialData := []byte("partial")
			if compressed {
				require.Greater(t, len(data), compressedLooseHeaderSize+1)
				partialData = data[:len(data)-1]
			}
			require.NoError(t, os.WriteFile(partial, partialData, 0o600))
			write := filepath.Join(dir, ".write-partial")
			require.NoError(t, os.WriteFile(write, []byte("write"), 0o600))
			expected := StagingSweepStats{FilesRemoved: 1, BytesRemoved: 5}
			orphanStaging := filepath.Join(dir, ".staging-orphan")
			future := filepath.Join(dir, ".staging-future")
			if compressed {
				orphanContent := bytes.Repeat([]byte("unreferenced compressed content"), 1024)
				orphan, err := store.WriteBytes(t.Context(), orphanContent, WriteOptions{Durability: AtomicPublication, Dedup: VerifyFullHash, Compression: LooseCompressionOptions{Enabled: true}})
				require.NoError(t, err)
				require.Equal(t, LooseEncodingZstd, orphan.Encoding)
				orphanData, err := os.ReadFile(orphan.Path)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(orphanStaging, orphanData, 0o600))
				header := encodeCompressedLooseHeader(1)
				header[4]++
				require.NoError(t, os.WriteFile(future, header[:], 0o600))
				expected.FilesRemoved++
				expected.BytesRemoved += int64(len(orphanData))
			}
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
			assert.NoFileExists(t, write)
			assert.NoFileExists(t, partial)
			if compressed {
				assert.NoFileExists(t, orphanStaging)
				assert.FileExists(t, future)
			}
			expected.FilesRemoved++
			expected.BytesRemoved += int64(len(partialData))
			assert.Equal(t, expected, stats)
		})
	}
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
