package backup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestForgetPreservesRetainedIncrementalRestore(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	r := initTestRepo(t)
	dbPath, contentDir, dataDir, writer := seedBackupFixture(t)
	opts := createOpts(dbPath, contentDir, dataDir, t.TempDir())
	first, err := Create(ctx, r, newTestApp(), opts)
	require.NoError(err)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO notes (created_at) VALUES ('2026-02-01T00:00:00Z')`)
	require.NoError(err)
	second, err := Create(ctx, r, newTestApp(), opts)
	require.NoError(err)
	require.Positive(second.DB.MapChainDepth)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO notes (created_at) VALUES ('2026-03-01T00:00:00Z')`)
	require.NoError(err)
	third, err := Create(ctx, r, newTestApp(), opts)
	require.NoError(err)

	_, err = Forget(ctx, r, ForgetOptions{SnapshotIDs: []string{first.SnapshotID}})
	require.ErrorIs(err, ErrSnapshotRequired)
	snapshots, err := r.ListSnapshots()
	require.NoError(err)
	assert.Len(snapshots, 3)

	preview, err := Forget(ctx, r, ForgetOptions{SnapshotIDs: []string{third.SnapshotID}, DryRun: true})
	require.NoError(err)
	assert.Equal([]string{third.SnapshotID}, preview.Selected)
	assert.Empty(preview.Forgotten)
	snapshots, err = r.ListSnapshots()
	require.NoError(err)
	assert.Len(snapshots, 3)

	result, err := Forget(ctx, r, ForgetOptions{SnapshotIDs: []string{third.SnapshotID, third.SnapshotID}})
	require.NoError(err)
	assert.Equal([]string{third.SnapshotID}, result.Forgotten)
	verified, err := Verify(ctx, r, newTestApp(), VerifyOptions{All: true})
	require.NoError(err)
	assert.Empty(verified.Problems)
	_, err = Restore(ctx, r, newTestApp(), RestoreOptions{
		SnapshotID: second.SnapshotID, TargetDir: filepath.Join(t.TempDir(), "restored"),
	})
	require.NoError(err)

	// Removal of the last recovery point requires a separate, explicit opt-in.
	selection := []string{first.SnapshotID, second.SnapshotID}
	_, err = Forget(ctx, r, ForgetOptions{SnapshotIDs: selection})
	require.ErrorIs(err, ErrLastSnapshot)
	result, err = Forget(ctx, r, ForgetOptions{SnapshotIDs: selection, AllowEmpty: true})
	require.NoError(err)
	assert.Equal([]string{second.SnapshotID, first.SnapshotID}, result.Forgotten)
	snapshots, err = r.ListSnapshots()
	require.NoError(err)
	assert.Empty(snapshots)
}

func TestForgetRejectsInvalidSelectionBeforeDeletion(t *testing.T) {
	require := require.New(t)
	r := initTestRepo(t)
	id, err := r.WriteManifest(testManifest("2026-07-01T00:00:00Z", "", 0))
	require.NoError(err)
	for _, selection := range [][]string{nil, {id, "unknown"}} {
		_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: selection, AllowEmpty: true})
		require.Error(err)
		_, err = r.LoadManifest(id)
		require.NoError(err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = Forget(canceled, r, ForgetOptions{SnapshotIDs: []string{id}, AllowEmpty: true})
	require.ErrorIs(err, context.Canceled)
	_, err = r.LoadManifest(id)
	require.NoError(err)
}

func TestForgetOrdersDependenciesNotTimestamps(t *testing.T) {
	require := require.New(t)
	r := initTestRepo(t)
	parent, err := r.WriteManifest(testManifest("2026-07-03T00:00:00Z", "", 0))
	require.NoError(err)
	child, err := r.WriteManifest(testManifest("2026-07-01T00:00:00Z", parent, 1))
	require.NoError(err)
	sibling, err := r.WriteManifest(testManifest("2026-07-02T00:00:00Z", parent, 1))
	require.NoError(err)
	result, err := Forget(t.Context(), r, ForgetOptions{
		SnapshotIDs: []string{parent, child, sibling}, AllowEmpty: true, DryRun: true,
	})
	require.NoError(err)
	require.Len(result.Selected, 3)
	require.Equal(parent, result.Selected[2], "both children must be removed durably before their parent")
}

func TestForgetUsesRepositoryLock(t *testing.T) {
	require := require.New(t)
	r := initTestRepo(t)
	id, err := r.WriteManifest(testManifest("2026-07-01T00:00:00Z", "", 0))
	require.NoError(err)
	lock, err := r.AcquireExclusiveLock("create", false)
	require.NoError(err)
	defer func() { require.NoError(lock.Release()) }()
	_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{id}, AllowEmpty: true})
	require.ErrorIs(err, ErrRepoLocked)
	_, err = r.LoadManifest(id)
	require.NoError(err)
}

// A process suspended past lockStaleAfter can lose its lock to another
// operation, which then relies on the snapshots it can see.
func TestForgetStopsRemovingAfterLosingLock(t *testing.T) {
	setup := func(t *testing.T) (*Repo, []string) {
		t.Helper()
		r := initTestRepo(t)
		var ids []string
		for _, createdAt := range []string{"2026-07-01T00:00:00Z", "2026-07-02T00:00:00Z", "2026-07-03T00:00:00Z"} {
			id, err := r.WriteManifest(testManifest(createdAt, "", 0))
			require.NoError(t, err)
			ids = append(ids, id)
		}
		return r, ids
	}
	remaining := func(t *testing.T, r *Repo) []string {
		t.Helper()
		snapshots, err := r.ListSnapshots()
		require.NoError(t, err)
		var ids []string
		for _, m := range snapshots {
			ids = append(ids, m.SnapshotID)
		}
		return ids
	}

	t.Run("before the first removal", func(t *testing.T) {
		require := require.New(t)
		r, ids := setup(t)
		var successor *RepoLock
		result, err := Forget(t.Context(), r, ForgetOptions{SnapshotIDs: ids[:2], Precondition: func() error {
			var err error
			successor, err = r.AcquireExclusiveLock("create", true)
			return err
		}})
		require.ErrorIs(err, errLockLost)
		require.Empty(result.Forgotten)
		require.NoError(successor.Release())
		require.ElementsMatch(ids, remaining(t, r))
	})

	t.Run("between removals", func(t *testing.T) {
		require := require.New(t)
		r, ids := setup(t)
		oldRead := readHeartbeatLock
		t.Cleanup(func() { readHeartbeatLock = oldRead })
		checks := 0
		readHeartbeatLock = func(f io.Reader) ([]byte, error) {
			if checks++; checks > 1 {
				return []byte(`{"id":"successor"}`), nil
			}
			return oldRead(f)
		}
		result, err := Forget(t.Context(), r, ForgetOptions{SnapshotIDs: ids[:2]})
		require.ErrorIs(err, errLockLost)
		require.Len(result.Forgotten, 1)
		require.Len(remaining(t, r), 2)
	})
}

func TestForgetPreconditionRunsUnderLockBeforeDeletion(t *testing.T) {
	require := require.New(t)
	r := initTestRepo(t)
	id, err := r.WriteManifest(testManifest("2026-07-01T00:00:00Z", "", 0))
	require.NoError(err)
	refused := errors.New("repository changed hands")
	calls := 0
	_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{id}, AllowEmpty: true, Precondition: func() error {
		calls++
		// Another writer cannot take the repository while the check runs.
		_, lockErr := r.AcquireExclusiveLock("claim", false)
		require.ErrorIs(lockErr, ErrRepoLocked)
		return refused
	}})
	require.ErrorIs(err, refused)
	require.Equal(1, calls)
	_, err = r.LoadManifest(id)
	require.NoError(err)

	result, err := Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{id}, AllowEmpty: true, Precondition: func() error { return nil }})
	require.NoError(err)
	require.Equal([]string{id}, result.Forgotten)
}

func TestForgetRejectsSymlinkedSnapshots(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		t.Run(map[bool]string{true: "preview", false: "delete"}[dryRun], func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			r := initTestRepo(t)
			other := initTestRepo(t)
			id, err := other.WriteManifest(testManifest("2026-07-01T00:00:00Z", "", 0))
			require.NoError(err)
			require.NoError(os.Remove(r.Path(snapshotsDirName)))
			err = os.Symlink(other.Path(snapshotsDirName), r.Path(snapshotsDirName))
			if err != nil && runtime.GOOS == "windows" {
				t.Skipf("symlink creation unavailable: %v", err)
			}
			require.NoError(err)
			_, err = Forget(t.Context(), r, ForgetOptions{
				SnapshotIDs: []string{id}, AllowEmpty: true, DryRun: dryRun,
			})
			require.Error(err)
			_, err = other.LoadManifest(id)
			assert.NoError(err, "another repository's manifest must remain untouched")
		})
	}
}

func TestForgetCancelsWhileWaitingForSharedLock(t *testing.T) {
	require := require.New(t)
	r := initTestRepo(t)
	id, err := r.WriteManifest(testManifest("2026-07-01T00:00:00Z", "", 0))
	require.NoError(err)
	shared, err := r.AcquireSharedLock("verify", false)
	require.NoError(err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := Forget(ctx, r, ForgetOptions{SnapshotIDs: []string{id}, AllowEmpty: true})
		done <- err
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		require.NoError(shared.Release())
		<-done
	})
	require.Eventually(func() bool {
		_, err := os.Stat(r.Path(locksDirName, exclusiveLockName))
		return err == nil
	}, 5*time.Second, 5*time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(err, context.Canceled)
	case <-time.After(2 * time.Second):
		require.FailNow("forget did not cancel while the shared lock remained held")
	}
	_, err = r.LoadManifest(id)
	require.NoError(err)
	// The canceled waiter must release its claim, even while the reader lives.
	reader, err := r.AcquireSharedLock("verify", false)
	require.NoError(err)
	require.NoError(reader.Release())
}

func TestForgetDamagedParentNamesReadableChildren(t *testing.T) {
	require := require.New(t)
	r := initTestRepo(t)
	parent, err := r.WriteManifest(testManifest("2026-07-03T00:00:00Z", "", 0))
	require.NoError(err)
	child, err := r.WriteManifest(testManifest("2026-07-01T00:00:00Z", parent, 1))
	require.NoError(err)
	sibling, err := r.WriteManifest(testManifest("2026-07-02T00:00:00Z", parent, 1))
	require.NoError(err)
	require.NoError(os.WriteFile(r.Path(snapshotsDirName, parent+manifestExt), []byte("{"), 0o600))
	_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{parent}})
	require.ErrorIs(err, ErrSnapshotRequired)
	require.ErrorContains(err, child)
	require.ErrorContains(err, sibling)
}

func TestForgetDamagedManifestLastAndUnselected(t *testing.T) {
	require := require.New(t)
	r := initTestRepo(t)
	first, err := r.WriteManifest(testManifest("2026-07-01T00:00:00Z", "", 0))
	require.NoError(err)
	require.NoError(os.WriteFile(r.Path(snapshotsDirName, first+manifestExt), []byte("{"), 0o600))
	_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{first}})
	require.ErrorIs(err, ErrLastSnapshot)
	second, err := r.WriteManifest(testManifest("2026-07-02T00:00:00Z", "", 0))
	require.NoError(err)
	require.NoError(os.WriteFile(r.Path(snapshotsDirName, second+manifestExt), []byte("{"), 0o600))
	_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{first}, AllowEmpty: true})
	require.ErrorContains(err, second)
	_, err = os.Stat(r.Path(snapshotsDirName, first+manifestExt))
	require.NoError(err)
}

func TestForgetWorksAroundLostManifest(t *testing.T) {
	require := require.New(t)
	r := initTestRepo(t)
	write := func(createdAt, parent string, depth int) string {
		id, err := r.WriteManifest(testManifest(createdAt, parent, depth))
		require.NoError(err)
		return id
	}
	lost := write("2026-07-01T00:00:00Z", "", 0)
	orphan := write("2026-07-02T00:00:00Z", lost, 1)
	child := write("2026-07-03T00:00:00Z", orphan, 2)
	good := write("2026-07-04T00:00:00Z", "", 0)
	newer := write("2026-07-05T00:00:00Z", good, 1)
	require.NoError(os.Remove(r.Path(snapshotsDirName, lost+manifestExt)))
	forget := func(ids ...string) error {
		_, err := Forget(t.Context(), r, ForgetOptions{SnapshotIDs: ids})
		return err
	}

	require.ErrorIs(forget(orphan), ErrSnapshotRequired, "the lost manifest may come back")
	require.ErrorIs(forget(good, newer), ErrLastSnapshot, "only snapshots that cannot be restored would remain")
	require.NoError(forget(newer))
	require.NoError(forget(orphan, child))
	remaining, err := r.ListSnapshots()
	require.NoError(err)
	require.Len(remaining, 1)
	require.Equal(good, remaining[0].SnapshotID)
}

func TestForgetDamagedManifestUnblocksRepository(t *testing.T) {
	require := require.New(t)
	r := initTestRepo(t)
	dbPath, contentDir, dataDir, _ := seedBackupFixture(t)
	opts := createOpts(dbPath, contentDir, dataDir, t.TempDir())
	first, err := Create(t.Context(), r, newTestApp(), opts)
	require.NoError(err)
	second, err := Create(t.Context(), r, newTestApp(), opts)
	require.NoError(err)
	require.NoError(os.WriteFile(r.Path(snapshotsDirName, second.SnapshotID+manifestExt), []byte("{"), 0o600))
	_, err = r.ListSnapshots()
	require.ErrorContains(err, second.SnapshotID)
	_, err = Prune(t.Context(), r, newTestApp(), PruneOptions{})
	require.ErrorContains(err, second.SnapshotID)

	result, err := Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{second.SnapshotID}})
	require.NoError(err)
	require.Equal([]string{second.SnapshotID}, result.Forgotten)
	list, err := r.ListSnapshots()
	require.NoError(err)
	require.Len(list, 1)
	require.Equal(first.SnapshotID, list[0].SnapshotID)
	_, err = Prune(t.Context(), r, newTestApp(), PruneOptions{})
	require.NoError(err)
	_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{first.SnapshotID}, AllowEmpty: true})
	require.NoError(err)

	newer := testManifest("2026-07-03T00:00:00Z", "", 0)
	newer.MinReaderVersion = SupportedReaderVersion + 1
	id, err := r.WriteManifest(newer)
	require.NoError(err)
	_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{id}, AllowEmpty: true})
	require.ErrorContains(err, "requires reader version")
	_, err = os.Stat(r.Path(snapshotsDirName, id+manifestExt))
	require.NoError(err)
}
