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

func TestSweepStagingScansBothLayouts(t *testing.T) {
	for _, tt := range []struct {
		name string
		opts LayoutOptions
	}{
		{"same", LayoutOptions{Staging: StagingSameDirectory}},
		{"store", LayoutOptions{Staging: StagingStoreDirectory, StagingDir: "tmp"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			layout, err := NewLayout(t.TempDir(), tt.opts)
			require.NoError(t, err)
			dir := layout.LooseStagingDir(hashForTest([]byte("content")))
			require.NoError(t, os.MkdirAll(dir, 0o700))
			path := filepath.Join(dir, ".write-test")
			retained := filepath.Join(dir, ".staging-test")
			require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
			require.NoError(t, os.WriteFile(retained, []byte("y"), 0o600))
			for _, skipped := range []string{"pa", "abc"} {
				path := filepath.Join(layout.Root(), skipped, ".write-test")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
			}
			coordinator := NewCoordinator()
			lease, err := coordinator.AcquireMaintenance(t.Context())
			require.NoError(t, err)
			stats, err := SweepLooseStaging(t.Context(), layout, lease)
			require.NoError(t, err)
			require.NoError(t, lease.Release())
			assert.Equal(t, StagingSweepStats{FilesRemoved: 2, BytesRemoved: 2}, stats)
			assert.NoFileExists(t, path)
			assert.FileExists(t, retained)
			assert.NoFileExists(t, filepath.Join(layout.Root(), "pa", ".write-test"))
			assert.FileExists(t, filepath.Join(layout.Root(), "abc", ".write-test"))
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

func TestMaintenanceSweepsStaging(t *testing.T) {
	for _, method := range []string{"pack", "orphans"} {
		for _, complete := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/complete=%t", method, complete), func(t *testing.T) {
				layout := layoutForStoreTest(t)
				catalog := newMaintenanceCatalog()
				catalog.referencesComplete = complete
				maintainer := newMaintainerForTest(t, catalog, layout, DefaultLimits())
				dir := layout.LooseStagingDir(hashForTest([]byte("content")))
				require.NoError(t, os.MkdirAll(dir, 0o700))
				path := filepath.Join(dir, ".write-partial")
				require.NoError(t, os.WriteFile(path, []byte("partial"), 0o600))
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
				assert.Equal(t, StagingSweepStats{FilesRemoved: 1, BytesRemoved: 7}, stats)
				assert.NoFileExists(t, path)
			})
		}
	}
}

func TestMaintenanceRemovesOrphansBeforeStagingError(t *testing.T) {
	for _, method := range []string{"pack", "orphans"} {
		t.Run(method, func(t *testing.T) {
			layout := layoutForStoreTest(t)
			catalog := newMaintenanceCatalog()
			maintainer := newMaintainerForTest(t, catalog, layout, DefaultLimits())
			hash := hashForTest([]byte("orphan"))
			path := layout.LoosePath(hash)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte("orphan"), 0o600))
			require.NoError(t, os.WriteFile(layout.LooseStagingDir(hash), []byte("not a directory"), 0o600))
			var err error
			if method == "pack" {
				_, err = maintainer.Pack(t.Context(), PackOptions{})
			} else {
				_, err = maintainer.SweepOrphans(t.Context())
			}
			require.Error(t, err)
			assert.NoFileExists(t, path)
		})
	}
}

func TestRepairRepeatedFailuresLimitPreservedCopies(t *testing.T) {
	content := []byte("verified repair on repeated failure")
	hash := hashForTest(content)
	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep=%t", keep), func(t *testing.T) {
			layout := layoutForStoreTest(t)
			store, err := NewLooseStore(layout)
			require.NoError(t, err)
			original := publishLooseRepairFile
			publishLooseRepairFile = func(_, _ string, _ fs.FileInfo) (looseRepairPublishResult, error) {
				return looseRepairPublishResult{KeepStaging: keep}, errors.New("injected failure")
			}
			t.Cleanup(func() { publishLooseRepairFile = original })
			for range 2 {
				_, err := store.Repair(t.Context(), bytes.NewReader(content), LooseIdentity{Hash: hash, Size: int64(len(content))}, RepairOptions{Durability: AtomicPublication})
				require.Error(t, err)
				files := matchingFiles(t, layout.LooseStagingDir(hash), looseStagingPrefix)
				if keep {
					require.Equal(t, []string{filepath.Join(layout.LooseStagingDir(hash), looseStagingPrefix+hash.String())}, files)
					assert.Equal(t, content, mustReadFile(t, files[0]))
				} else {
					assert.Empty(t, files)
				}
			}
		})
	}
}

func TestRepairPromotionKeepsVerifiedCopyOnFailure(t *testing.T) {
	content := []byte("verified repair kept after failed replacement")
	hash := hashForTest(content)
	for _, api := range []string{"loose", "backend"} {
		t.Run(api, func(t *testing.T) {
			layout := layoutForStoreTest(t)
			stagingDir := layout.LooseStagingDir(hash)
			promoted := func() []string {
				names, err := filepath.Glob(filepath.Join(stagingDir, looseStagingPrefix+"*"))
				require.NoError(t, err)
				return names
			}
			var synced bool
			replaceErr := errors.New("injected replacement failure")
			replace := func(staged string) error {
				if api == "backend" {
					assert.True(t, synced, "promotion must be synced before replacement")
				}
				assert.Equal(t, []string{staged}, promoted())
				return replaceErr
			}
			var err error
			if api == "loose" {
				originalPublish := publishLooseRepairFile
				publishLooseRepairFile = func(staged, final string, _ fs.FileInfo) (looseRepairPublishResult, error) {
					assert.Equal(t, layout.LoosePath(hash), final)
					return looseRepairPublishResult{KeepStaging: true}, replace(staged)
				}
				t.Cleanup(func() { publishLooseRepairFile = originalPublish })
				store, newErr := NewLooseStore(layout)
				require.NoError(t, newErr)
				var result WriteResult
				result, err = store.Repair(t.Context(), bytes.NewReader(content), LooseIdentity{Hash: hash, Size: int64(len(content))}, RepairOptions{Durability: DurablePublication})
				assert.False(t, result.Created)
			} else {
				originalSync, originalReplace := syncFilesystemRootDir, replaceRootLoose
				syncFilesystemRootDir = func(dir *os.Root) error {
					synced = synced || (filepath.Clean(dir.Name()) == stagingDir && len(promoted()) == 1)
					return originalSync(dir)
				}
				replaceRootLoose = func(root *os.Root, staged, _ string) error {
					return replace(filepath.Join(layout.Root(), staged))
				}
				t.Cleanup(func() { syncFilesystemRootDir, replaceRootLoose = originalSync, originalReplace })
				backend, newErr := NewFilesystemBackend(layout, FilesystemBackendOptions{})
				require.NoError(t, newErr)
				require.NoError(t, backend.ReplaceOwnership(t.Context(), Ownership{Format: OwnershipFormatV1, Vault: "test-vault", Store: "test-store", Epoch: "epoch-1"}, nil))
				_, err = backend.RepairLoose(t.Context(), hash, bytes.NewReader(content), PublishOptions{Durability: DurablePublication, ExpectedSize: int64(len(content)), SizeKnown: true})
			}
			require.ErrorIs(t, err, replaceErr)
			kept := promoted()
			if api == "backend" {
				assert.Empty(t, kept)
				return
			}
			require.Len(t, kept, 1)
			assert.Equal(t, content, mustReadFile(t, kept[0]))
			_, err = sweepLooseStaging(t.Context(), layout)
			require.NoError(t, err)
			assert.Equal(t, content, mustReadFile(t, kept[0]))
			assert.NoFileExists(t, layout.LoosePath(hash))
		})
	}
}

func TestRepairHoldsStripeUntilPreservedCopyCleanup(t *testing.T) {
	content := []byte("repair cleanup holds publication stripe")
	hash := hashForTest(content)
	layout := layoutForStoreTest(t)
	store, err := NewLooseStore(layout)
	require.NoError(t, err)
	originalPublish, originalRemove := publishLooseRepairFile, removeLooseStagingFile
	started, release := make(chan struct{}), make(chan struct{})
	publishLooseRepairFile = func(_, _ string, _ fs.FileInfo) (looseRepairPublishResult, error) {
		return looseRepairPublishResult{}, errors.New("injected failure")
	}
	removeLooseStagingFile = func(path string) error {
		if filepath.Base(path) == looseStagingPrefix+hash.String() {
			close(started)
			<-release
		}
		return originalRemove(path)
	}
	t.Cleanup(func() { publishLooseRepairFile, removeLooseStagingFile = originalPublish, originalRemove })
	done := make(chan error, 1)
	go func() {
		_, err := store.Repair(t.Context(), bytes.NewReader(content), LooseIdentity{Hash: hash, Size: int64(len(content))}, RepairOptions{Durability: AtomicPublication})
		done <- err
	}()
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = store.Repair(ctx, bytes.NewReader(content), LooseIdentity{Hash: hash, Size: int64(len(content))}, RepairOptions{Durability: AtomicPublication})
	close(release)
	require.Error(t, <-done)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}
