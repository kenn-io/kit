package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/pack"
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

func TestForgetDamagedManifestRestoresOperations(t *testing.T) {
	require := require.New(t)
	r := initTestRepo(t)
	dbPath, contentDir, dataDir, _ := seedBackupFixture(t)
	opts := createOpts(dbPath, contentDir, dataDir, t.TempDir())
	first, err := Create(t.Context(), r, newTestApp(), opts)
	require.NoError(err)
	_, err = Create(t.Context(), r, newTestApp(), opts)
	require.NoError(err)
	bad := "20260101T000000Z-00000000000000000000000000000000"
	require.NoError(os.WriteFile(r.Path(snapshotsDirName, bad+manifestExt), []byte("{"), 0o600))
	_, err = r.ListSnapshots()
	require.ErrorContains(err, bad)
	_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{first.SnapshotID}})
	require.ErrorContains(err, bad)
	result, err := Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{bad}})
	require.NoError(err)
	require.Equal([]string{bad}, result.Forgotten)
	listed, err := r.ListSnapshots()
	require.NoError(err)
	require.Len(listed, 2)
	third, err := Create(t.Context(), r, newTestApp(), opts)
	require.NoError(err)
	_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{third.SnapshotID}})
	require.NoError(err)
	_, err = Prune(t.Context(), r, newTestApp(), PruneOptions{})
	require.NoError(err)
}

func TestForgetDamagedManifestDependencies(t *testing.T) {
	require := require.New(t)
	r := initTestRepo(t)
	parent, err := r.WriteManifest(testManifest("2026-07-01T00:00:00Z", "", 0))
	require.NoError(err)
	child, err := r.WriteManifest(testManifest("2026-07-02T00:00:00Z", parent, 1))
	require.NoError(err)
	sibling, err := r.WriteManifest(testManifest("2026-07-03T00:00:00Z", parent, 1))
	require.NoError(err)
	path := r.Path(snapshotsDirName, parent+manifestExt)
	require.NoError(os.WriteFile(path, []byte("{"), 0o600))
	_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{parent}})
	require.ErrorIs(err, ErrSnapshotRequired)
	require.ErrorContains(err, child)
	require.ErrorContains(err, sibling)
	_, err = os.Stat(path)
	require.NoError(err)
	result, err := Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{parent, child, sibling}, AllowEmpty: true, DryRun: true})
	require.NoError(err)
	require.Equal(parent, result.Selected[2])
	require.Empty(result.Forgotten)
	_, err = os.Stat(path)
	require.NoError(err)
	result, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{parent, child, sibling}, AllowEmpty: true})
	require.NoError(err)
	require.Equal(parent, result.Forgotten[2])
}

func TestForgetDamagedManifestLastAndUnselected(t *testing.T) {
	require := require.New(t)
	r := initTestRepo(t)
	first, err := r.WriteManifest(testManifest("2026-07-01T00:00:00Z", "", 0))
	require.NoError(err)
	require.NoError(os.WriteFile(r.Path(snapshotsDirName, first+manifestExt), []byte("{"), 0o600))
	_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{first}})
	require.ErrorIs(err, ErrLastSnapshot)
	_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{first, "typo"}, AllowEmpty: true})
	require.ErrorIs(err, os.ErrNotExist)
	second, err := r.WriteManifest(testManifest("2026-07-02T00:00:00Z", "", 0))
	require.NoError(err)
	require.NoError(os.WriteFile(r.Path(snapshotsDirName, second+manifestExt), []byte("{"), 0o600))
	_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{first}, AllowEmpty: true})
	require.ErrorContains(err, second)
	result, err := Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{first, second}, AllowEmpty: true, DryRun: true})
	require.NoError(err)
	require.ElementsMatch([]string{first, second}, result.Selected)
	require.NoError(os.Remove(r.Path(snapshotsDirName, second+manifestExt)))
	result, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{first}, AllowEmpty: true})
	require.NoError(err)
	require.Equal([]string{first}, result.Forgotten)
}

func TestForgetRefusesTypeMismatch(t *testing.T) {
	for name, data := range map[string]string{
		"unknown first": `{"unknown":true,"created_at":3}`,
		"type first":    `{"created_at":3,"unknown":true}`,
		"type alone":    `{"created_at":3}`,
		"version type":  `{"min_reader_version":"new"}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := initTestRepo(t)
			id := "20260701T000000Z-00000000000000000000000000000000"
			path := r.Path(snapshotsDirName, id+manifestExt)
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			_, err := Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{id}, AllowEmpty: true})
			require.Error(t, err)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, data, string(got))
		})
	}
}

func TestForgetClassifiesManifestDamage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func([]byte) []byte
		forget bool
	}{
		{"empty", func([]byte) []byte { return nil }, true},
		{"truncated", func([]byte) []byte { return []byte("{") }, true},
		{"changed value", func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"msgvault_version": "`), []byte(`"msgvault_version": "changed`), 1)
		}, true},
		{"missing fields", func([]byte) []byte { return []byte(`{}`) }, false},
		{"null document", func([]byte) []byte { return []byte(`null`) }, false},
		{"duplicate before", func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"format_version":`), []byte(`"format_version":null,"format_version":`), 1)
		}, false},
		{"duplicate after", func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"format_version": 1`), []byte(`"format_version": 1,"format_version":null`), 1)
		}, false},
		{"null auxiliary", func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"attachments":`), []byte(`"auxiliary":[null],"attachments":`), 1)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := initTestRepo(t)
			id, err := r.WriteManifest(testManifest("2026-07-01T00:00:00Z", "", 0))
			require.NoError(t, err)
			_, err = r.WriteManifest(testManifest("2026-07-02T00:00:00Z", "", 0))
			require.NoError(t, err)
			path := r.Path(snapshotsDirName, id+manifestExt)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			changed := tc.change(data)
			if tc.name == "duplicate before" || tc.name == "duplicate after" {
				changed = bytes.Replace(changed, []byte(`"msgvault_version": "`), []byte(`"msgvault_version": "changed`), 1)
			}
			require.NotEqual(t, data, changed)
			require.NoError(t, os.WriteFile(path, changed, 0o600))
			_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{id}})
			if tc.forget {
				require.NoError(t, err)
				_, err = os.Stat(path)
				require.ErrorIs(t, err, os.ErrNotExist)
			} else {
				require.Error(t, err)
				got, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, changed, got)
			}
		})
	}
}

func TestForgetCanonicalInvalidManifest(t *testing.T) {
	r := initTestRepo(t)
	m := testManifest("2026-07-01T00:00:00Z", "", 0)
	m.FormatVersion = portableMetadataManifestVersion
	m.MinReaderVersion = portableMetadataManifestVersion
	m.DB.Engine = "sqlite"
	m.Metadata = &ManifestMetadata{Format: "test-json-v1", Blob: pack.ComputeBlobID(nil).String()}
	id, err := r.WriteManifest(m)
	require.NoError(t, err)
	_, err = r.WriteManifest(testManifest("2026-07-02T00:00:00Z", "", 0))
	require.NoError(t, err)
	_, err = r.LoadManifest(id)
	require.ErrorContains(t, err, "also carries SQLite page-map authority")
	_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{id}})
	require.NoError(t, err)
}

func TestForgetRefusesNullNonNullableFields(t *testing.T) {
	for _, field := range []string{"created_at", "min_reader_version", "db", "DB.page_size", "metadata.recipe"} {
		t.Run(field, func(t *testing.T) {
			r := initTestRepo(t)
			id, err := r.WriteManifest(testManifest("2026-07-01T00:00:00Z", "", 0))
			require.NoError(t, err)
			_, err = r.WriteManifest(testManifest("2026-07-02T00:00:00Z", "", 0))
			require.NoError(t, err)
			path := r.Path(snapshotsDirName, id+manifestExt)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			var manifest map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &manifest))
			switch field {
			case "DB.page_size":
				var db map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(manifest["db"], &db))
				db["page_size"] = json.RawMessage("null")
				manifest["DB"], err = json.Marshal(db)
				require.NoError(t, err)
				delete(manifest, "db")
			case "metadata.recipe":
				manifest["metadata"] = json.RawMessage(`{"recipe":null}`)
			default:
				manifest[field] = json.RawMessage("null")
			}
			data, err = json.Marshal(manifest)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, data, 0o600))
			_, err = Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{id}})
			require.Error(t, err)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, data, got)
		})
	}
}

func TestLoadManifestAcceptsWriterNulls(t *testing.T) {
	r := initTestRepo(t)
	m := testManifest("2026-07-01T00:00:00Z", "", 0)
	m.Stats = json.RawMessage(`{"value":null,"large":1e1000}`)
	id, err := r.WriteManifest(m)
	require.NoError(t, err)
	path := r.Path(snapshotsDirName, id+manifestExt)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	data = bytes.Replace(data, []byte("{"), []byte(`{"metadata":null,"auxiliary":null,`), 1)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	_, err = r.LoadManifest(id)
	require.NoError(t, err)
}

func TestForgetRefusesUnreadableManifestWithoutProvenDamage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, *Repo) string
		message string
	}{
		{"newer reader", func(t *testing.T, r *Repo) string {
			t.Helper()
			m := testManifest("2026-07-01T00:00:00Z", "", 0)
			m.MinReaderVersion = SupportedReaderVersion + 1
			id, err := r.WriteManifest(m)
			require.NoError(t, err)
			return id
		}, "upgrade the reader"},
		{"newer reader with changed field", func(t *testing.T, r *Repo) string {
			t.Helper()
			m := testManifest("2026-07-01T00:00:00Z", "", 0)
			m.MinReaderVersion = SupportedReaderVersion + 1
			id, err := r.WriteManifest(m)
			require.NoError(t, err)
			path := r.Path(snapshotsDirName, id+manifestExt)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			changed := bytes.Replace(data, []byte(`"db": {`), []byte(`"db": "new format", "unused": {`), 1)
			require.NotEqual(t, data, changed)
			require.NoError(t, os.WriteFile(path, changed, 0o600))
			return id
		}, "parsing snapshot"},
		{"unknown field", func(t *testing.T, r *Repo) string {
			t.Helper()
			id, err := r.WriteManifest(testManifest("2026-07-01T00:00:00Z", "", 0))
			require.NoError(t, err)
			path := r.Path(snapshotsDirName, id+manifestExt)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, bytes.Replace(data, []byte("{"), []byte(`{"unknown":true,`), 1), 0o600))
			return id
		}, "fields this reader does not know"},
		{"read failure", func(t *testing.T, r *Repo) string {
			t.Helper()
			id := "20260701T000000Z-00000000000000000000000000000000"
			require.NoError(t, os.Mkdir(r.Path(snapshotsDirName, id+manifestExt), 0o700))
			return id
		}, "loading snapshot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := initTestRepo(t)
			id := tc.prepare(t, r)
			_, err := Forget(t.Context(), r, ForgetOptions{SnapshotIDs: []string{id}, AllowEmpty: true})
			require.ErrorContains(t, err, tc.message)
			_, err = os.Stat(r.Path(snapshotsDirName, id+manifestExt))
			require.NoError(t, err)
		})
	}
}
