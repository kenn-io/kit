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
			_, err = loose.Write(t.Context(), source, WriteOptions{ExpectedHash: hash, Durability: AtomicPublication, Dedup: VerifyFullHash})
			require.NoError(t, err)
		}
		return
	}
	for _, mode := range []string{"same", "tmp", "."} {
		for _, api := range []string{"loose", "backend"} {
			for _, sweep := range []string{"orphans", "pack", "staging"} {
				t.Run(mode+"/"+api+"/"+sweep, func(t *testing.T) {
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
					maintainer := newMaintainerForTest(t, newMaintenanceCatalog(), layout, DefaultLimits())
					var stats StagingSweepStats
					switch sweep {
					case "orphans":
						var result OrphanSweepStats
						result, err = maintainer.SweepOrphans(t.Context())
						stats = result.Staging
					case "pack":
						var result PackStats
						result, err = maintainer.Pack(t.Context(), PackOptions{})
						stats = result.Staging
					case "staging":
						stats, err = maintainer.SweepStaging(t.Context())
					}
					require.NoError(t, err)
					assert.Equal(t, StagingSweepStats{FilesRemoved: 1, BytesRemoved: 64 << 10}, stats)
				})
			}
		}
	}
}

func TestSweepStagingPreservesOtherFilesAndWaitsForWriter(t *testing.T) {
	layout, err := NewLayout(t.TempDir(), LayoutOptions{Staging: StagingSameDirectory})
	require.NoError(t, err)
	shard := filepath.Join(layout.Root(), "ab")
	require.NoError(t, os.MkdirAll(shard, 0o700))
	staging := filepath.Join(shard, ".staging-partial")
	other := filepath.Join(shard, ".other")
	require.NoError(t, os.WriteFile(staging, []byte("partial"), 0o600))
	require.NoError(t, os.WriteFile(other, []byte("keep"), 0o600))
	rootStaging := filepath.Join(layout.Root(), ".staging-root")
	require.NoError(t, os.WriteFile(rootStaging, []byte("root"), 0o600))
	link := filepath.Join(shard, ".staging-link")
	if err := os.Symlink(other, link); err != nil {
		t.Logf("symlink unavailable: %v", err)
		link = ""
	}
	synctest.Test(t, func(t *testing.T) {
		coordinator := NewCoordinator()
		maintainer, err := NewMaintainer(newMaintenanceCatalog(), layout, MaintainerOptions{Coordinator: coordinator, Limits: DefaultLimits()})
		require.NoError(t, err)
		defer func() { assert.NoError(t, maintainer.Close()) }()
		write, err := coordinator.AcquireMutation(t.Context())
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		_, err = maintainer.SweepStaging(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.FileExists(t, staging)
		require.NoError(t, write.Release())
		stats, err := maintainer.SweepStaging(t.Context())
		require.NoError(t, err)
		assert.Equal(t, StagingSweepStats{FilesRemoved: 1, BytesRemoved: 7}, stats)
		assert.FileExists(t, other)
		assert.FileExists(t, rootStaging)
		if link != "" {
			_, err := os.Lstat(link)
			assert.NoError(t, err)
		}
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
				path := filepath.Join(layout.Root(), dir, ".staging-test")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
			}
			maintainer := newMaintainerForTest(t, newMaintenanceCatalog(), layout, DefaultLimits())
			stats, err := maintainer.SweepStaging(t.Context())
			require.NoError(t, err)
			assert.Equal(t, StagingSweepStats{FilesRemoved: 1, BytesRemoved: 1}, stats)
			for _, dir := range []string{".", "ab", "xy", "AF", "pa"} {
				path := filepath.Join(layout.Root(), dir, ".staging-test")
				if dir == tt.removed {
					assert.NoFileExists(t, path)
				} else {
					assert.FileExists(t, path)
				}
			}
		})
	}
}
