package packstore

import (
	"bufio"
	"bytes"
	"context"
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

func TestMaintenanceSweepsStaging(t *testing.T) {
	for _, method := range []string{"pack", "orphans"} {
		for _, complete := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/complete=%t", method, complete), func(t *testing.T) {
				layout := layoutForStoreTest(t)
				catalog := newMaintenanceCatalog()
				catalog.referencesComplete = complete
				maintainer := newMaintainerForTest(t, catalog, layout, DefaultLimits())
				path := filepath.Join(layout.Root(), ".write-partial")
				retained := filepath.Join(layout.Root(), ".staging-retained")
				require.NoError(t, os.WriteFile(path, []byte("partial"), 0o600))
				require.NoError(t, os.WriteFile(retained, []byte("repair"), 0o600))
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
				assert.FileExists(t, retained)
			})
		}
	}
}

func TestStagingSweepKeepsVerifiedRepairBeforeReplace(t *testing.T) {
	content := []byte("verified repair awaiting replacement")
	hash := hashForTest(content)
	for _, api := range []string{"loose", "backend"} {
		t.Run(api, func(t *testing.T) {
			layout := layoutForStoreTest(t)
			// A sweep at the replacement step stands in for one that runs after
			// the process dies there with the caller's source already consumed.
			sweepAtReplace := func(staged string) {
				_, err := sweepLooseStaging(t.Context(), layout)
				require.NoError(t, err)
				assert.FileExists(t, staged)
			}
			if api == "loose" {
				original := publishLooseRepairFile
				publishLooseRepairFile = func(staged, final string, pin fs.FileInfo) (looseRepairPublishResult, error) {
					sweepAtReplace(staged)
					return original(staged, final, pin)
				}
				t.Cleanup(func() { publishLooseRepairFile = original })
				store, err := NewLooseStore(layout)
				require.NoError(t, err)
				_, err = store.Repair(t.Context(), bytes.NewReader(content), LooseIdentity{Hash: hash, Size: int64(len(content))}, RepairOptions{Durability: AtomicPublication})
				require.NoError(t, err)
			} else {
				original := replaceRootLoose
				replaceRootLoose = func(root *os.Root, staged, final string) error {
					sweepAtReplace(filepath.Join(layout.Root(), staged))
					return original(root, staged, final)
				}
				t.Cleanup(func() { replaceRootLoose = original })
				backend, err := NewFilesystemBackend(layout, FilesystemBackendOptions{})
				require.NoError(t, err)
				require.NoError(t, backend.ReplaceOwnership(t.Context(), Ownership{Format: OwnershipFormatV1, Vault: "test-vault", Store: "test-store", Epoch: "epoch-1"}, nil))
				_, err = backend.RepairLoose(t.Context(), hash, bytes.NewReader(content), PublishOptions{Durability: AtomicPublication, ExpectedSize: int64(len(content)), SizeKnown: true})
				require.NoError(t, err)
			}
			assert.Equal(t, content, mustReadFile(t, layout.LoosePath(hash)))
		})
	}
}
