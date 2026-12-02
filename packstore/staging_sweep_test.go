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
	"runtime"
	"strings"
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
		if os.Getenv("KIT_STAGING_CHILD_API") == "restore" {
			rootHandle, err := os.OpenRoot(root)
			require.NoError(t, err)
			defer func() { _ = rootHandle.Close() }()
			_, err = RestoreLoose(t.Context(), rootHandle, hash, source, WriteOptions{ExpectedHash: hash, ExpectedSize: 128 << 10, SizeKnown: true, Durability: AtomicPublication, Dedup: VerifyFullHash})
			require.NoError(t, err)
		} else if os.Getenv("KIT_STAGING_CHILD_API") == "backend" {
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
	for _, api := range []string{"loose", "backend", "restore"} {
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
				if api == "restore" {
					stagingDir = filepath.Dir(layout.LoosePath(hash))
				}
				paths, err := filepath.Glob(filepath.Join(stagingDir, looseWritePrefix+"*"))
				require.NoError(t, err)
				require.Len(t, paths, 1)
				if api == "restore" {
					assert.True(t, strings.HasPrefix(filepath.Base(paths[0]), looseRestorePrefix))
				}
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
			if runtime.GOOS != "windows" {
				require.Error(t, err)
			}
			assert.NoFileExists(t, path)
		})
	}
}

type cancelAfterRemoval struct {
	context.Context
	paths []string
	err   error
}

func (c cancelAfterRemoval) Err() error {
	for _, path := range c.paths {
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return c.err
		}
	}
	return c.Context.Err()
}

func TestMaintenanceReturnsPartialStagingCountsOnCancellation(t *testing.T) {
	for _, method := range []string{"pack", "orphans"} {
		for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
			t.Run(method+"/"+cause.Error(), func(t *testing.T) {
				layout, err := NewLayout(t.TempDir(), LayoutOptions{Staging: StagingStoreDirectory, StagingDir: "."})
				require.NoError(t, err)
				first := filepath.Join(layout.Root(), ".write-a")
				second := filepath.Join(layout.Root(), ".write-b")
				require.NoError(t, os.WriteFile(first, []byte("first"), 0o600))
				require.NoError(t, os.WriteFile(second, []byte("second"), 0o600))
				catalog := newMaintenanceCatalog()
				catalog.referencesComplete = false
				maintainer := newMaintainerForTest(t, catalog, layout, DefaultLimits())
				ctx := cancelAfterRemoval{Context: t.Context(), paths: []string{first, second}, err: cause}
				var stats StagingSweepStats
				if method == "pack" {
					result, err := maintainer.Pack(ctx, PackOptions{})
					require.NoError(t, err)
					stats = result.Staging
				} else {
					result, err := maintainer.SweepOrphans(ctx)
					require.NoError(t, err)
					stats = result.Staging
				}
				assert.True(t, stats.Truncated)
				assert.Equal(t, 1, stats.FilesRemoved)
				if _, err := os.Stat(first); errors.Is(err, fs.ErrNotExist) {
					assert.EqualValues(t, 5, stats.BytesRemoved)
					assert.FileExists(t, second)
				} else {
					assert.EqualValues(t, 6, stats.BytesRemoved)
					assert.FileExists(t, first)
					assert.NoFileExists(t, second)
				}
			})
		}
	}
}

func TestStagingSweepLayouts(t *testing.T) {
	for _, tt := range []struct {
		name string
		opts LayoutOptions
	}{
		{"same", LayoutOptions{Staging: StagingSameDirectory}},
		{"store", LayoutOptions{Staging: StagingStoreDirectory, StagingDir: "tmp"}},
		{"root", LayoutOptions{Staging: StagingStoreDirectory, StagingDir: "."}},
	} {
		for _, method := range []string{"standalone", "pack", "orphans"} {
			for _, complete := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/complete=%t", tt.name, method, complete), func(t *testing.T) {
					layout, err := NewLayout(t.TempDir(), tt.opts)
					require.NoError(t, err)
					dir := layout.LooseStagingDir(hashForTest([]byte("content")))
					require.NoError(t, os.MkdirAll(dir, 0o700))
					staged := filepath.Join(dir, ".write-partial")
					retained := filepath.Join(dir, ".staging-retained")
					require.NoError(t, os.WriteFile(staged, []byte("partial"), 0o600))
					require.NoError(t, os.WriteFile(retained, []byte("retained"), 0o600))
					for _, skipped := range []string{"abc", "zz", "AF"} {
						path := filepath.Join(layout.Root(), skipped, ".write-test")
						require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
						require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
					}
					rootFile := filepath.Join(layout.Root(), ".write-report")
					if tt.name != "root" {
						require.NoError(t, os.WriteFile(rootFile, []byte("report"), 0o600))
					}
					shard := filepath.Join(layout.Root(), "ab")
					require.NoError(t, os.MkdirAll(shard, 0o700))
					restoreFile := filepath.Join(shard, looseRestorePrefix+"partial")
					require.NoError(t, os.WriteFile(restoreFile, []byte("restore"), 0o600))
					shardFile := filepath.Join(shard, ".write-app")
					if tt.name != "same" {
						require.NoError(t, os.WriteFile(shardFile, []byte("application"), 0o600))
					}
					var stats StagingSweepStats
					if method == "standalone" {
						lease, err := NewCoordinator().AcquireMaintenance(t.Context())
						require.NoError(t, err)
						stats, err = SweepLooseStaging(t.Context(), layout, lease)
						require.NoError(t, err)
						require.NoError(t, lease.Release())
					} else {
						catalog := newMaintenanceCatalog()
						catalog.referencesComplete = complete
						maintainer := newMaintainerForTest(t, catalog, layout, DefaultLimits())
						if method == "pack" {
							result, err := maintainer.Pack(t.Context(), PackOptions{})
							require.NoError(t, err)
							stats = result.Staging
						} else {
							result, err := maintainer.SweepOrphans(t.Context())
							require.NoError(t, err)
							stats = result.Staging
						}
					}
					assert.Equal(t, StagingSweepStats{FilesRemoved: 2, BytesRemoved: 14}, stats)
					assert.NoFileExists(t, staged)
					assert.NoFileExists(t, restoreFile)
					assert.FileExists(t, retained)
					if tt.name != "root" {
						assert.FileExists(t, rootFile)
					}
					if tt.name != "same" {
						assert.FileExists(t, shardFile)
					}
					for _, skipped := range []string{"abc", "zz", "AF"} {
						assert.FileExists(t, filepath.Join(layout.Root(), skipped, ".write-test"))
					}
				})
			}
		}
	}
}

func TestStagingSweepRejectsSymlinkedStoreDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on Windows")
	}
	for _, method := range []string{"standalone", "pack", "orphans"} {
		t.Run(method, func(t *testing.T) {
			layout, err := NewLayout(t.TempDir(), LayoutOptions{Staging: StagingStoreDirectory, StagingDir: "tmp"})
			require.NoError(t, err)
			target := filepath.Join(layout.Root(), "application")
			require.NoError(t, os.Mkdir(target, 0o700))
			file := filepath.Join(target, ".write-report")
			require.NoError(t, os.WriteFile(file, []byte("report"), 0o600))
			require.NoError(t, os.Symlink("application", filepath.Join(layout.Root(), "tmp")))
			if method == "standalone" {
				lease, err := NewCoordinator().AcquireMaintenance(t.Context())
				require.NoError(t, err)
				_, err = SweepLooseStaging(t.Context(), layout, lease)
				require.NoError(t, lease.Release())
				require.Error(t, err)
			} else {
				catalog := newMaintenanceCatalog()
				maintainer := newMaintainerForTest(t, catalog, layout, DefaultLimits())
				if method == "pack" {
					_, err = maintainer.Pack(t.Context(), PackOptions{})
				} else {
					_, err = maintainer.SweepOrphans(t.Context())
				}
				require.Error(t, err)
			}
			assert.Equal(t, []byte("report"), mustReadFile(t, file))
		})
	}
}
