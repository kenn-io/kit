package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/pack"
)

// seedBackupFixture builds a WAL sqlite DB (frozenTestSchema from
// frozen_test.go) plus a matching loose attachments dir, and returns
// (dbPath, attachmentsDir, dataDir, writer).
func seedBackupFixture(tb testing.TB) (string, string, string, *sql.DB) {
	tb.Helper()
	require := require.New(tb)
	tb.Helper()
	dataDir := tb.TempDir()
	attachmentsDir := filepath.Join(dataDir, "content")
	contentA := []byte("first attachment content")
	contentB := []byte("second attachment content, longer")
	refA := writeLooseAttachment(tb, attachmentsDir, contentA)
	refB := writeLooseAttachment(tb, attachmentsDir, contentB)

	dbPath := filepath.Join(dataDir, "app.db")
	db, err := sql.Open("sqlite3", dbPath+"?_journal_mode=WAL&_busy_timeout=5000")
	require.NoError(err)
	tb.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(tb.Context(), frozenTestSchema)
	require.NoError(err)
	_, err = db.ExecContext(tb.Context(), `INSERT INTO notes (created_at) VALUES ('2026-01-01T00:00:00Z')`)
	require.NoError(err)
	_, err = db.ExecContext(tb.Context(),
		`INSERT INTO blobs (content_hash, storage_path, size, preview_hash, preview_path)
		 VALUES (?, ?, ?, '', ''), (?, ?, ?, '', '')`,
		refA.Hash, refA.Hash[:2]+"/"+refA.Hash, refA.Size,
		refB.Hash, refB.Hash[:2]+"/"+refB.Hash, refB.Size)
	require.NoError(err)
	return dbPath, attachmentsDir, dataDir, db
}

func createOpts(dbPath, attachmentsDir, dataDir string, cacheDir string) CreateOptions {
	return CreateOptions{
		DBPath:     dbPath,
		ContentDir: attachmentsDir,
		DataDir:    dataDir,
		Extras:     ExtrasSpec{Dirs: []ExtrasDirSpec{{Name: "deletions"}}},
		CacheDir:   cacheDir,
	}
}

func buildAttachmentHistory(tb testing.TB, base, count int) (*Repo, CreateOptions, func()) {
	tb.Helper()
	ctx := tb.Context()
	r, err := Init(filepath.Join(tb.TempDir(), "repo"))
	require.NoError(tb, err)
	dbPath, attachmentsDir, dataDir, db := seedBackupFixture(tb)
	opts := createOpts(dbPath, attachmentsDir, dataDir, tb.TempDir())
	app := newTestApp()
	var added ContentRef
	var content []byte
	next := 0
	add := func() {
		content = []byte(fmt.Sprintf("attachment %d", next))
		added = writeLooseAttachment(tb, attachmentsDir, content)
		next++
		_, err := db.ExecContext(ctx,
			`INSERT INTO blobs (content_hash, storage_path, size, preview_hash, preview_path) VALUES (?, ?, ?, '', '')`,
			added.Hash, added.Hash[:2]+"/"+added.Hash, added.Size)
		require.NoError(tb, err)
	}
	for range base {
		add()
	}
	total := count
	if base > 0 {
		total++
	}
	if total == 0 {
		return r, opts, add
	}
	if base == 0 {
		add()
	}
	parent, err := Create(ctx, r, app, opts)
	require.NoError(tb, err)
	known, err := r.LoadBlobIndex()
	require.NoError(tb, err)
	fetch := func(id pack.BlobID) ([]byte, error) { return r.ReadBlob(known, id, nil, app.PackFileExtension()) }
	parentHash, err := loadParentHashMap(r, parent, opts.CacheDir, fetch)
	require.NoError(tb, err)
	var segments [][]ContentRef
	for _, id := range parent.Attachments.Lists {
		refs, _, err := LoadListRefs(r, known, []string{id}, nil, app.PackFileExtension())
		require.NoError(tb, err)
		segments = append(segments, refs)
	}
	for range total - 1 {
		add()
		func() {
			pair, err := acquireScanSession(ctx, dbPath, NoopFreezeCoordinator{}, opts.SQLiteOpener)
			require.NoError(tb, err)
			defer func() { _ = pair.file.Close() }()
			defer func() { _ = pair.session.Close() }()
			stats, err := app.FrozenView(pair.session).Stats(ctx)
			require.NoError(tb, err)
			scan, err := ScanPages(ctx, pair.file, pair.session.PageSize, pair.session.PageCount, parentHash, nil)
			require.NoError(tb, err)
			appender := NewPackAppender(r, known, pack.DefaultZstdLevel, nil, app.PackFileExtension())
			defer appender.Abort()
			delta, err := storePageBlobs(ctx, pair.file, scan, appender, opts.Jobs, newProgressEmitter(nil))
			require.NoError(tb, err)
			require.NoError(tb, pair.session.Close())
			require.NoError(tb, pair.file.Close())
			keyframe, depth, err := decideKeyframe(r, parent, parentHash, known)
			require.NoError(tb, err)
			mapObj, err := buildPageMapObject(r, parent, true, delta, keyframe, fetch)
			require.NoError(tb, err)
			mapBlob, _, err := appender.Add(mapObj)
			require.NoError(tb, err)
			parentHash = &PageHashMap{PageSize: scan.PageSize, PageCount: scan.PageCount, Hashes: scan.Hashes}
			var hashObj []byte
			if keyframe {
				hashObj = EncodeHashKeyframe(parentHash)
			} else {
				hashObj = EncodeHashDelta(BuildHashDelta(scan))
			}
			hashBlob, _, err := appender.Add(hashObj)
			require.NoError(tb, err)
			_, _, err = appender.Add(content)
			require.NoError(tb, err)
			sizes := make([]int, len(segments))
			for i, segment := range segments {
				sizes[i] = len(segment)
			}
			keep := keptListSegments(sizes, 1)
			var tail []ContentRef
			for _, segment := range segments[keep:] {
				tail = append(tail, segment...)
			}
			tail = append(tail, added)
			listObj, err := EncodeAttachmentList(tail)
			require.NoError(tb, err)
			listBlob, _, err := appender.Add(listObj)
			require.NoError(tb, err)
			lists := append(slices.Clone(parent.Attachments.Lists[:keep]), listBlob.String())
			segments = append(segments[:keep], tail)
			lock, err := r.AcquireExclusiveLock("create", false)
			require.NoError(tb, err)
			sealed, err := sealSnapshotCapture(ctx, r, lock, appender, newProgressEmitter(nil))
			require.NoError(tb, err)
			require.NoError(tb, lock.Release())
			createdAt, err := nextCreatedAt(time.Now(), parent)
			require.NoError(tb, err)
			m := *parent
			m.ParentID = parent.SnapshotID
			m.SnapshotID = ""
			m.CreatedAt = createdAt.Format(time.RFC3339)
			m.Stats = stats
			m.DB = ManifestDB{Engine: "sqlite", PageSize: scan.PageSize, PageCount: scan.PageCount, PageMap: mapBlob.String(), PageHashMap: hashBlob.String(), MapChainDepth: depth}
			m.Attachments.Lists = lists
			m.Attachments.Rows++
			m.Attachments.Blobs++
			m.Attachments.BlobBytes += added.Size
			m.NewPacks, m.NewIndex, m.BytesAdded = sealed.newPacks, sealed.newIndex, sealed.bytesAdded
			m.DurationSeconds = 0
			m.SnapshotID, err = r.WriteManifest(&m)
			require.NoError(tb, err)
			parent = &m
		}()
	}
	verified, err := Verify(ctx, r, app, VerifyOptions{All: true, Quick: true})
	require.NoError(tb, err)
	require.Empty(tb, verified.Problems)
	require.Len(tb, verified.Snapshots, total)
	return r, opts, add
}

func TestBuildAttachmentHistoryMatchesCreate(t *testing.T) {
	for _, base := range []int{0, 4} {
		t.Run(fmt.Sprintf("base-%d", base), func(t *testing.T) {
			fast, _, _ := buildAttachmentHistory(t, base, 8)
			realRepo := initTestRepo(t)
			dbPath, attachmentsDir, dataDir, db := seedBackupFixture(t)
			opts := createOpts(dbPath, attachmentsDir, dataDir, t.TempDir())
			next := 0
			add := func() {
				ref := writeLooseAttachment(t, attachmentsDir, []byte(fmt.Sprintf("attachment %d", next)))
				next++
				_, err := db.ExecContext(t.Context(),
					`INSERT INTO blobs (content_hash, storage_path, size, preview_hash, preview_path) VALUES (?, ?, ?, '', '')`,
					ref.Hash, ref.Hash[:2]+"/"+ref.Hash, ref.Size)
				require.NoError(t, err)
			}
			for range base {
				add()
			}
			if base > 0 {
				_, err := Create(t.Context(), realRepo, newTestApp(), opts)
				require.NoError(t, err)
			}
			for range 8 {
				add()
				_, err := Create(t.Context(), realRepo, newTestApp(), opts)
				require.NoError(t, err)
			}
			fastSnapshots, err := fast.ListSnapshots()
			require.NoError(t, err)
			realSnapshots, err := realRepo.ListSnapshots()
			require.NoError(t, err)
			require.Len(t, fastSnapshots, 8+min(base, 1))
			require.Len(t, realSnapshots, len(fastSnapshots))
			for i := range fastSnapshots {
				require.Equal(t, realSnapshots[i].Attachments.Lists, fastSnapshots[i].Attachments.Lists, "snapshot %d", i)
			}
			if base == 0 {
				known, err := fast.LoadBlobIndex()
				require.NoError(t, err)
				for i, expected := range [][]int{{3}, {3, 1}, {3, 2}, {3, 2, 1}, {7}} {
					var sizes []int
					for _, id := range fastSnapshots[i].Attachments.Lists {
						refs, _, err := LoadListRefs(fast, known, []string{id}, nil, testPackExt)
						require.NoError(t, err)
						sizes = append(sizes, len(refs))
					}
					require.Equal(t, expected, sizes, "snapshot %d", i)
				}
			}
		})
	}
}

func TestBuildAttachmentHistory(t *testing.T) {
	for _, base := range []int{0, 4} {
		t.Run(fmt.Sprintf("base-%d", base), func(t *testing.T) {
			count := 35
			if base == 0 {
				count++
			}
			r, opts, add := buildAttachmentHistory(t, base, count)
			result, err := Verify(t.Context(), r, newTestApp(), VerifyOptions{All: true})
			require.NoError(t, err)
			require.Empty(t, result.Problems)
			snapshots, err := r.ListSnapshots()
			require.NoError(t, err)
			anchorRows := 3
			if base > 0 {
				anchorRows = 6
			}
			keyframe := 0
			for i := 1; i < len(snapshots); i++ {
				if snapshots[i].DB.MapChainDepth == 0 {
					keyframe = i
					break
				}
			}
			require.NotZero(t, keyframe)
			require.Positive(t, snapshots[1].DB.MapChainDepth)
			check := func(m *Manifest, rows int, attachment string) {
				t.Helper()
				target := filepath.Join(t.TempDir(), "restore")
				_, err := Restore(t.Context(), r, newTestApp(), RestoreOptions{SnapshotID: m.SnapshotID, TargetDir: target})
				require.NoError(t, err)
				db, err := sql.Open("sqlite3", filepath.Join(target, "app.db"))
				require.NoError(t, err)
				defer func() { _ = db.Close() }()
				var got int
				require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM blobs").Scan(&got))
				require.Equal(t, rows, got)
				for _, expected := range []string{"first attachment content", attachment} {
					ref := writeLooseAttachment(t, t.TempDir(), []byte(expected))
					data, err := os.ReadFile(filepath.Join(target, "content", ref.Hash[:2], ref.Hash))
					require.NoError(t, err)
					require.Equal(t, expected, string(data))
				}
			}
			for _, i := range []int{0, 1, keyframe, len(snapshots) - 1} {
				check(snapshots[i], anchorRows+i, "attachment 0")
			}
			add()
			m, err := Create(t.Context(), r, newTestApp(), opts)
			require.NoError(t, err)
			latest := "attachment 36"
			if base > 0 {
				latest = "attachment 39"
			}
			check(m, anchorRows+len(snapshots), latest)
		})
	}
}

// TestCreateManifestReaderVersionTracksStoragePaths pins the compatibility
// gate for namespaced attachment paths: a snapshot restorable by placing
// every blob at the canonical "<aa>/<hash>" path stays at reader version 1,
// while one whose database records any other path requires the path-aware
// reader — a version-1 restore would report success with the database
// pointing at files that do not exist.
func TestCreateManifestReaderVersionTracksStoragePaths(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	r := initTestRepo(t)
	dbPath, attachmentsDir, dataDir, writer := seedBackupFixture(t)
	cacheDir := t.TempDir()

	m1, err := Create(ctx, r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)
	assert.Equal(FormatVersion, m1.FormatVersion)
	assert.Equal(MinReaderVersion, m1.MinReaderVersion,
		"an all-canonical snapshot must stay readable by version-1 readers")

	// The same content hash gains a second row at a namespaced path. The
	// per-hash MIN(storage_path) capture selection stays canonical, so the
	// gate must inspect every row, not the captured refs.
	ref := writeLooseAttachment(t, attachmentsDir, []byte("hash recorded at two paths"))
	_, err = writer.ExecContext(ctx,
		`INSERT INTO blobs (content_hash, storage_path, size, preview_hash, preview_path)
		 VALUES (?, ?, ?, '', ''), (?, ?, ?, '', '')`,
		ref.Hash, ref.Hash[:2]+"/"+ref.Hash, ref.Size,
		ref.Hash, "ns-source/"+ref.Hash[:2]+"/"+ref.Hash, ref.Size)
	require.NoError(err)

	m2, err := Create(ctx, r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)
	assert.Equal(dbPathManifestVersion, m2.FormatVersion)
	assert.Equal(dbPathManifestVersion, m2.MinReaderVersion,
		"a namespaced-path snapshot must be refused by version-1 readers")

	// The current reader restores it, of course.
	_, err = Restore(ctx, r, newTestApp(), RestoreOptions{TargetDir: filepath.Join(t.TempDir(), "restore")})
	require.NoError(err)
}

// TestStorePageBlobsJobsSerialMatchesParallel pins the --jobs contract for
// the pack stage: any worker count yields the same page-map delta (blob
// order, run set) and the same readable blobs as a strictly serial run,
// including dedup of identical blob content appearing in two plans.
func TestStorePageBlobsJobsSerialMatchesParallel(t *testing.T) {
	require := require.New(t)
	pageSize := uint32(4096)
	const runMinPages = 8
	const maxBlobPages = 32
	pageCount := uint64(120)

	path := filepath.Join(t.TempDir(), "pages")
	content := make([]byte, pageCount*uint64(pageSize))
	for p := range pageCount {
		fill := byte(p % 251)
		if p < runMinPages || (p >= 20 && p < 20+runMinPages) {
			fill = 0 // two identical zero regions: same blob content twice
		}
		start := p * uint64(pageSize)
		for i := range uint64(pageSize) {
			content[start+i] = fill
		}
	}
	require.NoError(os.WriteFile(path, content, 0o600))
	f, err := os.Open(path)
	require.NoError(err)
	defer func() { _ = f.Close() }()

	// Hand-crafted dirty set: two dedicated-blob regions with identical
	// content, plus enough scattered small ranges to split into multiple
	// grouped plans.
	dirty := []PageRange{
		{Start: 0, Count: runMinPages},
		{Start: 20, Count: runMinPages},
	}
	for i := range uint64(40) {
		dirty = append(dirty, PageRange{Start: 40 + i*2, Count: 2})
	}
	plans := planBlobs(dirty, runMinPages, maxBlobPages)
	require.Greater(len(plans), 3, "fixture must span dedicated and multiple grouped plans")

	run := func(jobs int) (*PageMap, *Repo, []IndexEntry) {
		r := initTestRepo(t)
		appender := NewPackAppender(r, map[pack.BlobID]IndexEntry{}, pack.DefaultZstdLevel, nil, testPackExt)
		delta, err := storePlannedPageBlobs(t.Context(), f, pageSize, pageCount, plans, appender, jobs, newProgressEmitter(nil))
		require.NoError(err)
		_, entries, err := appender.Finish()
		require.NoError(err)
		return delta, r, entries
	}
	serial, _, serialEntries := run(1)
	parallel, parallelRepo, parallelEntries := run(8)

	require.Equal(serial, parallel, "the delta must not depend on jobs")
	require.Len(parallelEntries, len(serialEntries))
	require.Less(len(parallel.Blobs), len(parallel.Runs),
		"the duplicate zero regions must share one blob")

	known := map[pack.BlobID]IndexEntry{}
	for _, e := range parallelEntries {
		known[e.Blob] = e
	}
	for _, id := range parallel.Blobs {
		blob, err := parallelRepo.ReadBlob(known, id, nil, testPackExt)
		require.NoError(err)
		require.Equal(id, pack.ComputeBlobID(blob))
	}
}

func TestCreateInitialSnapshot(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	r := initTestRepo(t)
	dbPath, attachmentsDir, dataDir, _ := seedBackupFixture(t)

	m, err := Create(t.Context(), r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, t.TempDir()))
	require.NoError(err)

	assert.NotEmpty(m.SnapshotID)
	assert.Empty(m.ParentID)
	assert.Equal("sqlite", m.DB.Engine)
	assert.Zero(m.DB.MapChainDepth, "initial snapshot is a keyframe")
	assert.Positive(m.DB.PageCount)
	assert.Equal([]string{"loose"}, m.Attachments.Layout)
	assert.Equal(int64(2), m.Attachments.Blobs)
	assert.Len(m.Attachments.Lists, 1)
	assert.Empty(m.Attachments.Recipes)
	assert.Equal(int64(2), mustParseStats(t, m.Stats).BlobRows)
	assert.NotEmpty(m.NewPacks)
	assert.NotEmpty(m.NewIndex)
	assert.Positive(m.BytesAdded)
	assert.Equal(newTestApp().ExcludedPaths(), m.Excluded)

	list, err := r.ListSnapshots()
	require.NoError(err)
	require.Len(list, 1)
	assert.Equal(m.SnapshotID, list[0].SnapshotID)

	// Repo config records the page size after the first backup.
	reopened, err := Open(r.Root())
	require.NoError(err)
	assert.Equal(int(m.DB.PageSize), reopened.Config().PageSize)

	// Staging is clean after a successful run.
	entries, err := os.ReadDir(r.Path("staging"))
	require.NoError(err)
	assert.Empty(entries)
}

func TestCreateIncrementalSnapshot(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	r := initTestRepo(t)
	dbPath, attachmentsDir, dataDir, db := seedBackupFixture(t)
	cacheDir := t.TempDir()

	m1, err := Create(t.Context(), r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)

	// Mutate: new message and a new attachment.
	contentC := []byte("third attachment added later")
	refC := writeLooseAttachment(t, attachmentsDir, contentC)
	_, err = db.ExecContext(t.Context(), `INSERT INTO notes (created_at) VALUES ('2026-02-01T00:00:00Z')`)
	require.NoError(err)
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO blobs (content_hash, storage_path, size, preview_hash, preview_path)
		 VALUES (?, ?, ?, '', '')`,
		refC.Hash, refC.Hash[:2]+"/"+refC.Hash, refC.Size)
	require.NoError(err)

	m2, err := Create(t.Context(), r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)

	assert.Equal(m1.SnapshotID, m2.ParentID)
	assert.Equal(1, m2.DB.MapChainDepth)
	assert.Equal(int64(3), m2.Attachments.Blobs)
	assert.Len(m2.Attachments.Lists, 2, "parent lists carried over plus one new segment")
	assert.Equal(m1.Attachments.Lists[0], m2.Attachments.Lists[0])
	assert.Less(m2.BytesAdded, m1.BytesAdded, "incremental adds a fraction of the initial bytes")

	// The cache was refreshed to the new snapshot.
	snapID, cached, err := LoadHashMapCache(cacheDir, r.Config().RepoID)
	require.NoError(err)
	assert.Equal(m2.SnapshotID, snapID)
	require.NotNil(cached)
	assert.Equal(m2.DB.PageCount, cached.PageCount)
}

// TestVerifyScanFileIdentityDetectsReplacement pins the freeze/scan identity
// check: the page scanner must read the same file the frozen SQLite session
// opened by path, so a database replaced at its path between the two opens
// fails the capture instead of storing a different file's bytes as page blobs.
func TestVerifyScanFileIdentityDetectsReplacement(t *testing.T) {
	require := require.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "app.db")
	require.NoError(os.WriteFile(path, []byte("real"), 0o600))
	f, err := os.Open(path)
	require.NoError(err)
	defer func() { _ = f.Close() }()

	require.NoError(verifyScanFileIdentity(f, path))

	impostor := filepath.Join(dir, "impostor.db")
	require.NoError(os.WriteFile(impostor, []byte("fake"), 0o600))
	if err := os.Rename(impostor, path); err != nil {
		// Windows refuses to rename over a file with an open handle, which
		// also forecloses the replacement this guard detects.
		t.Skip("cannot replace an open file on this platform")
	}
	require.ErrorContains(verifyScanFileIdentity(f, path), "was replaced")
}

func TestCreateReplacement(t *testing.T) {
	for _, tc := range []struct {
		name         string
		replacements int
		cancel       bool
	}{
		{name: "retry succeeds", replacements: 1},
		{name: "both attempts replaced", replacements: 2},
		{name: "canceled before retry", replacements: 1, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := initTestRepo(t)
			path, content, data, writer := seedBackupFixture(t)
			require.NoError(t, writer.Close())
			var replacements []string
			for range tc.replacements {
				replacement, _, _, db := seedBackupFixture(t)
				_, err := db.ExecContext(t.Context(), `INSERT INTO notes (created_at) VALUES ('2026-02-01'), ('2026-03-01')`)
				require.NoError(t, err)
				require.NoError(t, db.Close())
				replacements = append(replacements, replacement)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			coordinator := &recordingCoordinator{}
			if tc.cancel {
				coordinator.onEnd = cancel
			}
			opens := 0
			var first *sql.DB
			var renameErr error
			opts := createOpts(path, content, data, t.TempDir())
			opts.Freezer = coordinator
			opts.SQLiteOpener = SQLiteOpenFunc(func(path string, opts SQLiteOpenOptions) (*sql.DB, error) {
				if opens == 1 {
					require.Error(t, first.PingContext(t.Context()), "first connection should be closed")
				}
				if opens < len(replacements) {
					if renameErr = os.Rename(replacements[opens], path); renameErr != nil {
						return nil, renameErr
					}
				}
				opens++
				db, err := (DefaultSQLiteOpener{}).OpenSQLite(path, opts)
				if opens == 1 {
					first = db
				}
				return db, err
			})
			m, err := Create(ctx, r, newTestApp(), opts)
			if renameErr != nil && runtime.GOOS == "windows" {
				t.Skip("cannot replace an open file on this platform")
			}
			require.NoError(t, renameErr)
			list, listErr := r.ListSnapshots()
			require.NoError(t, listErr)
			if tc.cancel {
				require.ErrorIs(t, err, context.Canceled)
				require.Equal(t, 1, coordinator.begins)
				require.Empty(t, list)
				return
			}
			require.Equal(t, 2, opens)
			require.Equal(t, 2, coordinator.begins)
			if tc.replacements == 2 {
				require.ErrorContains(t, err, "was replaced")
				require.Empty(t, list)
				return
			}
			require.NoError(t, err)
			require.Len(t, list, 1)
			require.Equal(t, int64(3), mustParseStats(t, m.Stats).Notes)
			target := filepath.Join(t.TempDir(), "restored")
			_, err = Restore(t.Context(), r, newTestApp(), RestoreOptions{TargetDir: target})
			require.NoError(t, err)
			db, err := sql.Open("sqlite3", filepath.Join(target, "app.db"))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			var count int
			require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM notes").Scan(&count))
			require.Equal(t, 3, count)
		})
	}
}

func TestCreateReplacementTerminalErrors(t *testing.T) {
	for _, tc := range []string{"freezer", "opener", "opener canceled"} {
		t.Run(tc, func(t *testing.T) {
			r := initTestRepo(t)
			path, content, data, _ := seedBackupFixture(t)
			failure := errors.New("test failure")
			coordinator := &recordingCoordinator{}
			opens := 0
			if tc == "freezer" {
				coordinator.beginErr = failure
			}
			opts := createOpts(path, content, data, t.TempDir())
			opts.Freezer = coordinator
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			opts.SQLiteOpener = SQLiteOpenFunc(func(string, SQLiteOpenOptions) (*sql.DB, error) {
				opens++
				if tc == "opener canceled" {
					cancel()
				}
				return nil, failure
			})
			_, err := Create(ctx, r, newTestApp(), opts)
			require.ErrorIs(t, err, failure)
			require.NotErrorIs(t, err, context.Canceled)
			require.Equal(t, 1, coordinator.begins)
			if tc != "freezer" {
				require.Equal(t, 1, opens)
			} else {
				require.Zero(t, opens)
			}
		})
	}
}

// TestCreateSameSecondChainOrder covers the bug where two Create calls
// landing in the same wall-clock second produce snapshot IDs whose
// timestamp prefixes tie, leaving lexicographic order (what
// ListSnapshots/LatestSnapshot rely on) to fall back to the uncorrelated
// content-hash suffix. Create must bump CreatedAt so IDs stay strictly
// increasing regardless of wall-clock timing.
func TestCreateSameSecondChainOrder(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	r := initTestRepo(t)
	dbPath, attachmentsDir, dataDir, db := seedBackupFixture(t)
	cacheDir := t.TempDir()

	m1, err := Create(t.Context(), r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)

	_, err = db.ExecContext(t.Context(), `INSERT INTO notes (created_at) VALUES ('2026-02-01T00:00:00Z')`)
	require.NoError(err)
	m2, err := Create(t.Context(), r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)

	assert.Greater(m2.SnapshotID, m1.SnapshotID, "second snapshot's ID must sort after the first")
	assert.Equal(m1.SnapshotID, m2.ParentID)

	latest, err := r.LatestSnapshot()
	require.NoError(err)
	assert.Equal(m2.SnapshotID, latest.SnapshotID, "LatestSnapshot must return the true latest, not the older tie")

	_, err = db.ExecContext(t.Context(), `INSERT INTO notes (created_at) VALUES ('2026-03-01T00:00:00Z')`)
	require.NoError(err)
	m3, err := Create(t.Context(), r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)

	assert.Greater(m3.SnapshotID, m2.SnapshotID, "chain must keep extending in strictly increasing order")
	assert.Equal(m2.SnapshotID, m3.ParentID, "third snapshot's parent must be the second, not orphaned")
}

// seedPreviewFixture builds a fixture with one content file that also has a
// distinct preview blob, so the manifest counters exercise the preview
// population (content hash UNION preview hash).
func seedPreviewFixture(t *testing.T) (string, string, string) {
	t.Helper()
	require := require.New(t)
	t.Helper()
	dataDir := t.TempDir()
	attachmentsDir := filepath.Join(dataDir, "content")
	refA := writeLooseAttachment(t, attachmentsDir, []byte("content with a preview"))
	refT := writeLooseAttachment(t, attachmentsDir, []byte("preview bytes for A"))

	dbPath := filepath.Join(dataDir, "app.db")
	db, err := sql.Open("sqlite3", dbPath+"?_journal_mode=WAL&_busy_timeout=5000")
	require.NoError(err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), frozenTestSchema)
	require.NoError(err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO notes (created_at) VALUES ('2026-01-01T00:00:00Z')`)
	require.NoError(err)
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO blobs (content_hash, storage_path, size, preview_hash, preview_path)
		 VALUES (?, ?, ?, ?, ?)`,
		refA.Hash, refA.Hash[:2]+"/"+refA.Hash, refA.Size,
		refT.Hash, refT.Hash[:2]+"/"+refT.Hash)
	require.NoError(err)
	return dbPath, attachmentsDir, dataDir
}

// listUnion decodes a manifest's attachment lists into their ref union.
func listUnion(t *testing.T, r *Repo, m *Manifest) []ContentRef {
	t.Helper()
	known, err := r.LoadBlobIndex()
	require.NoError(t, err)
	refs, _, err := LoadListRefs(r, known, m.Attachments.Lists, nil, testPackExt)
	require.NoError(t, err)
	return refs
}

// TestCreatePreviewManifestCountersAgree pins Critical 2: a snapshot whose
// content files carry previews must produce manifest counters that agree, so
// full Verify reports no problems. Before the fix, stats.blob_files counted
// only content hashes (excluding previews) while Attachments.Blobs counted the
// captured refs (including previews), and Verify enforced equality between
// them.
func TestCreatePreviewManifestCountersAgree(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	r := initTestRepo(t)
	dbPath, attachmentsDir, dataDir := seedPreviewFixture(t)

	m, err := Create(t.Context(), r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, t.TempDir()))
	require.NoError(err)

	assert.Equal(int64(2), m.Attachments.Blobs, "one content blob plus one preview blob")
	assert.Equal(m.Attachments.Blobs, mustParseStats(t, m.Stats).BlobFiles, "stats population must match attachments")
	assert.Len(listUnion(t, r, m), 2, "list union must match the manifest counter")

	res, err := Verify(t.Context(), r, newTestApp(), VerifyOptions{})
	require.NoError(err)
	assert.Empty(res.Problems)
}

// TestCreateAttachmentDeletionKeepsVerifyClean pins Critical 1: after a local
// attachment deletion, a fresh snapshot must not inherit a parent list union
// that is a strict superset of the current ref set, or Verify would
// permanently fail otherwise healthy snapshots. Snapshot 2 must carry a fresh
// full list of exactly the surviving refs while snapshot 1 stays verifiable.
func TestCreateAttachmentDeletionKeepsVerifyClean(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	r := initTestRepo(t)
	dbPath, attachmentsDir, dataDir, db := seedBackupFixture(t)
	cacheDir := t.TempDir()

	m1, err := Create(t.Context(), r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)
	require.Equal(int64(2), m1.Attachments.Blobs)

	// Delete attachment B (highest id row) and its loose file.
	var hashB string
	require.NoError(db.QueryRowContext(t.Context(), `SELECT content_hash FROM blobs ORDER BY id DESC LIMIT 1`).Scan(&hashB))
	_, err = db.ExecContext(t.Context(), `DELETE FROM blobs WHERE content_hash = ?`, hashB)
	require.NoError(err)
	require.NoError(os.Remove(filepath.Join(attachmentsDir, hashB[:2], hashB)))

	m2, err := Create(t.Context(), r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)

	var hashA string
	require.NoError(db.QueryRowContext(t.Context(), `SELECT content_hash FROM blobs`).Scan(&hashA))
	require.NotEqual(hashB, hashA)

	assert.Equal(int64(1), m2.Attachments.Blobs, "only the surviving attachment is captured")
	union := listUnion(t, r, m2)
	require.Len(union, 1, "snapshot 2 list union must equal exactly the surviving ref")
	assert.Equal(hashA, union[0].Hash)

	res, err := Verify(t.Context(), r, newTestApp(), VerifyOptions{All: true})
	require.NoError(err)
	assert.Empty(res.Problems, "both snapshots verify cleanly after a deletion")
}

func TestKeptListSegments(t *testing.T) {
	thousands := func(n int) []int {
		sizes := make([]int, n)
		for i := range sizes {
			sizes[i] = 1000
		}
		return sizes
	}
	tests := []struct {
		name    string
		sizes   []int
		newRefs int
		want    int
	}{
		{"first snapshot", nil, 5, 0},
		{"small growth keeps a large list", []int{100}, 1, 1},
		{"equal sizes carry", []int{2, 1}, 1, 0},
		{"carry stops at a larger segment", []int{8, 2, 1}, 1, 1},
		{"no new refs keeps every segment", []int{8, 4}, 0, 2},
		{"no new refs at the bound keeps every segment", thousands(30), 0, 30},
		{"bound forces a merge without a carry", append(thousands(29), 5), 1, 29},
		{
			"over-bound parent merges its small tail",
			append([]int{1000}, slices.Repeat([]int{1}, 39)...), 0, 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, keptListSegments(tt.sizes, tt.newRefs))
		})
	}
}

func TestCreateMergesAttachmentListSegments(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	r := initTestRepo(t)
	dbPath, attachmentsDir, dataDir, db := seedBackupFixture(t)
	opts := createOpts(dbPath, attachmentsDir, dataDir, t.TempDir())
	addAttachment := func(content string) ContentRef {
		ref := writeLooseAttachment(t, attachmentsDir, []byte(content))
		_, err := db.ExecContext(ctx,
			`INSERT INTO blobs (content_hash, storage_path, size, preview_hash, preview_path)
			 VALUES (?, ?, ?, '', '')`,
			ref.Hash, ref.Hash[:2]+"/"+ref.Hash, ref.Size)
		require.NoError(err)
		return ref
	}

	// The fixture's two attachments plus 62 more make a 64-entry base list.
	for i := range 62 {
		addAttachment(fmt.Sprintf("base attachment %d", i))
	}
	first, err := Create(ctx, r, newTestApp(), opts)
	require.NoError(err)
	require.Len(first.Attachments.Lists, 1)
	base := first.Attachments.Lists[0]
	expected := listUnion(t, r, first)
	require.Len(expected, 64)

	// Segment counts after n one-attachment snapshots: the base plus one
	// segment per set bit of n, until n reaches the base size.
	wantSegments := map[int]int{1: 2, 2: 2, 3: 3, 31: 6, 32: 2, 63: 7}
	for n := 1; n <= 64; n++ {
		expected = append(expected, addAttachment(fmt.Sprintf("attachment %d", n)))
		m, err := Create(ctx, r, newTestApp(), opts)
		require.NoError(err)
		require.ElementsMatch(expected, listUnion(t, r, m), "snapshot %d union", n)
		if n < 64 {
			require.Equal(base, m.Attachments.Lists[0], "snapshot %d rewrote the base list", n)
		}
		if want, ok := wantSegments[n]; ok {
			assert.Len(m.Attachments.Lists, want, "snapshot %d segments", n)
		}
		if n == 64 {
			assert.Len(m.Attachments.Lists, 1, "growth equal to the base merges into one list")
		}
	}

	res, err := Verify(ctx, r, newTestApp(), VerifyOptions{All: true})
	require.NoError(err)
	assert.Empty(res.Problems)
}

func TestNextCreatedAt(t *testing.T) {
	t.Run("no parent returns now unchanged", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		now := time.Date(2026, 1, 1, 0, 0, 0, 123456789, time.UTC)
		got, err := nextCreatedAt(now, nil)
		require.NoError(err)
		assert.Equal(now, got)
	})

	t.Run("parent strictly before now returns now unchanged", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		now := time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)
		parent := &Manifest{CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)}
		got, err := nextCreatedAt(now, parent)
		require.NoError(err)
		assert.Equal(now, got)
	})

	t.Run("same second as parent bumps by one second", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		parentTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		now := parentTime.Add(500 * time.Millisecond)
		parent := &Manifest{CreatedAt: parentTime.Format(time.RFC3339)}
		got, err := nextCreatedAt(now, parent)
		require.NoError(err)
		assert.Equal(parentTime.Add(time.Second), got)
	})

	t.Run("now before parent (clock skew) still bumps forward", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		parentTime := time.Date(2026, 1, 1, 0, 0, 5, 0, time.UTC)
		now := parentTime.Add(-2 * time.Second)
		parent := &Manifest{CreatedAt: parentTime.Format(time.RFC3339)}
		got, err := nextCreatedAt(now, parent)
		require.NoError(err)
		assert.Equal(parentTime.Add(time.Second), got)
	})

	t.Run("malformed parent created_at is an error", func(t *testing.T) {
		require := require.New(t)
		parent := &Manifest{SnapshotID: "bad-parent", CreatedAt: "not-a-timestamp"}
		_, err := nextCreatedAt(time.Now(), parent)
		require.Error(err)
	})
}

// computeFileHashMap builds a full page-hash map directly from a database
// file, for constructing a self-consistent but wrong parent cache.
func computeFileHashMap(t *testing.T, path string, pageSize uint32) *PageHashMap {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Zero(t, len(data)%int(pageSize), "db file must be a whole number of pages")
	count := uint64(len(data)) / uint64(pageSize)
	hashes := make([]byte, count*pageHashSize)
	for p := range count {
		h := PageHash(data[p*uint64(pageSize) : (p+1)*uint64(pageSize)])
		copy(hashes[p*pageHashSize:], h[:])
	}
	return &PageHashMap{PageSize: pageSize, PageCount: count, Hashes: hashes}
}

// TestCreateRejectsForgedParentHashCache pins the parent-cache authentication:
// a self-consistent local hash-map cache keyed to the true parent snapshot ID
// but carrying the wrong page hashes must not be trusted on the ID match alone.
// Here the forged cache holds the CURRENT database's hashes, so trusting it
// would make the dirty scan see every page as unchanged and silently drop the
// edit from the child's delta — the child would then restore to the parent,
// losing data. The keyframe parent's page-hash-map blob ID authenticates the
// cache and forces a repository rebuild instead.
func TestCreateRejectsForgedParentHashCache(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	r := initTestRepo(t)
	dbPath, attachmentsDir, dataDir, db := seedBackupFixture(t)
	cacheDir := t.TempDir()

	m1, err := Create(ctx, r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)
	require.Zero(m1.DB.MapChainDepth, "the first snapshot is a keyframe")

	// Edit an existing row in place (same-length value) so page content changes
	// but the page count does not, then flush the WAL into the main file.
	_, err = db.ExecContext(t.Context(), `UPDATE notes SET created_at = '2099-09-09T09:09:09Z' WHERE id = 1`)
	require.NoError(err)
	_, err = db.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`)
	require.NoError(err)

	forged := computeFileHashMap(t, dbPath, m1.DB.PageSize)
	require.Equal(m1.DB.PageCount, forged.PageCount,
		"the in-place edit must not change the page count, so geometry alone cannot reject the cache")
	require.NoError(SaveHashMapCache(cacheDir, r.Config().RepoID, m1.SnapshotID, forged))

	m2, err := Create(ctx, r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)
	require.Equal(m1.SnapshotID, m2.ParentID)
	dbAtSnap2, err := os.ReadFile(dbPath)
	require.NoError(err)

	target := filepath.Join(t.TempDir(), "restore")
	_, err = Restore(ctx, r, newTestApp(), RestoreOptions{SnapshotID: m2.SnapshotID, TargetDir: target})
	require.NoError(err)
	restored, err := os.ReadFile(filepath.Join(target, "app.db"))
	require.NoError(err)
	require.True(bytes.Equal(dbAtSnap2, restored),
		"the forged parent cache must be rejected so the child snapshot captures the edit")
}

// TestCreateRejectsForgedDeltaParentHashCache pins the delta-parent half of
// the same contract: a delta-chained parent (MapChainDepth > 0) carries no
// full-map digest in the frozen format, so its local hash-map cache cannot be
// authenticated end to end and must be ignored in favor of a repository
// rebuild. Here the parent snapshot is a delta, and the forged cache holds the
// CURRENT database's hashes; trusting it would make the dirty scan see every
// page as unchanged and drop the edit from the child's delta. The repository
// chain rebuild recovers the true parent hashes and captures the edit.
func TestCreateRejectsForgedDeltaParentHashCache(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	r := initTestRepo(t)
	dbPath, attachmentsDir, dataDir, db := seedBackupFixture(t)
	cacheDir := t.TempDir()

	m1, err := Create(ctx, r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)
	require.Zero(m1.DB.MapChainDepth, "the first snapshot is a keyframe")

	// A first in-place edit produces a delta child so the next parent is a
	// delta, not a keyframe.
	_, err = db.ExecContext(t.Context(), `UPDATE notes SET created_at = '2098-08-08T08:08:08Z' WHERE id = 1`)
	require.NoError(err)
	_, err = db.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`)
	require.NoError(err)
	m2, err := Create(ctx, r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)
	require.Positive(m2.DB.MapChainDepth, "the parent of the forged run must be a delta")

	// A second in-place edit is the change the forged cache would hide.
	_, err = db.ExecContext(t.Context(), `UPDATE notes SET created_at = '2099-09-09T09:09:09Z' WHERE id = 1`)
	require.NoError(err)
	_, err = db.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`)
	require.NoError(err)

	forged := computeFileHashMap(t, dbPath, m2.DB.PageSize)
	require.Equal(m2.DB.PageCount, forged.PageCount,
		"the in-place edit must not change the page count, so geometry alone cannot reject the cache")
	require.NoError(SaveHashMapCache(cacheDir, r.Config().RepoID, m2.SnapshotID, forged))

	m3, err := Create(ctx, r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)
	require.Equal(m2.SnapshotID, m3.ParentID)
	dbAtSnap3, err := os.ReadFile(dbPath)
	require.NoError(err)

	target := filepath.Join(t.TempDir(), "restore")
	_, err = Restore(ctx, r, newTestApp(), RestoreOptions{SnapshotID: m3.SnapshotID, TargetDir: target})
	require.NoError(err)
	restored, err := os.ReadFile(filepath.Join(target, "app.db"))
	require.NoError(err)
	require.True(bytes.Equal(dbAtSnap3, restored),
		"the forged delta-parent cache must be ignored so the child snapshot captures the edit")
}

// badPackExtApp overrides the pack file extension, for exercising the
// validation at each flow's entry.
type badPackExtApp struct {
	App
	ext string
}

func (a badPackExtApp) PackFileExtension() string { return a.ext }

// TestFlowsRejectBadPackExtension pins validatePackExtension at every flow
// entry: packPath concatenates the extension straight into a path component,
// so a separator- or traversal-carrying extension must fail loudly before
// any pack is written or read, and a multi-dot extension would make
// pack.OpenReader derive the wrong pack ID once packs are encrypted.
func TestFlowsRejectBadPackExtension(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	r := initTestRepo(t)
	dbPath, attachmentsDir, dataDir, _ := seedBackupFixture(t)

	for _, ext := range []string{"", ".", "kpack", ".k/pack", `.k\pack`, "../evil", ".backup.pack", ".k:pack"} {
		app := badPackExtApp{App: newTestApp(), ext: ext}
		_, err := Create(ctx, r, app, createOpts(dbPath, attachmentsDir, dataDir, t.TempDir()))
		require.ErrorContains(err, "pack file extension", "Create ext %q", ext)
		_, err = Verify(ctx, r, app, VerifyOptions{})
		require.ErrorContains(err, "pack file extension", "Verify ext %q", ext)
		_, err = Restore(ctx, r, app, RestoreOptions{TargetDir: filepath.Join(t.TempDir(), "x")})
		require.ErrorContains(err, "pack file extension", "Restore ext %q", ext)
	}
}

// TestCreateHonorsCancellationAfterAttachments pins that Create keeps
// watching ctx once attachment capture — the last inherently ctx-aware stage
// — completes: a cancellation landing there must stop the backup before
// extras capture and sealing, and above all must not publish a manifest for
// a backup the caller canceled.
func TestCreateHonorsCancellationAfterAttachments(t *testing.T) {
	require := require.New(t)
	r := initTestRepo(t)
	dbPath, attachmentsDir, dataDir, _ := seedBackupFixture(t)
	require.NoError(os.MkdirAll(filepath.Join(dataDir, "deletions"), 0o700))
	require.NoError(os.WriteFile(filepath.Join(dataDir, "deletions", "a.json"), []byte("{}"), 0o600))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opts := createOpts(dbPath, attachmentsDir, dataDir, t.TempDir())
	opts.Progress = func(ev ProgressEvent) {
		if ev.Stage == ProgressStageAttachments && ev.Final {
			cancel()
		}
	}
	_, err := Create(ctx, r, newTestApp(), opts)
	require.ErrorIs(err, context.Canceled)

	latest, err := r.LatestSnapshot()
	require.NoError(err)
	require.Nil(latest, "no snapshot may be published after cancellation")
}

// A process suspended past lockStaleAfter can lose its lock to a prune, which
// then deletes packs that no manifest references yet.
func TestCreateRefusesToPublishAfterLosingLock(t *testing.T) {
	require := require.New(t)
	r := initTestRepo(t)
	dbPath, attachmentsDir, dataDir, _ := seedBackupFixture(t)
	opts := createOpts(dbPath, attachmentsDir, dataDir, t.TempDir())
	opts.Progress = func(ev ProgressEvent) {
		if ev.Stage == ProgressStageSeal && ev.Final {
			_, err := Prune(t.Context(), r, newTestApp(), PruneOptions{ForceUnlock: true})
			require.NoError(err)
		}
	}

	_, err := Create(t.Context(), r, newTestApp(), opts)

	require.ErrorIs(err, errLockLost)
	latest, err := r.LatestSnapshot()
	require.NoError(err)
	require.Nil(latest)

	// The failed backup must not leave an index of deleted packs for the next one.
	opts.Progress = nil
	m, err := Create(t.Context(), r, newTestApp(), opts)
	require.NoError(err)
	assertPrunedRestore(t, r, m.SnapshotID)
}

func TestCreateAfterCancelReusesSealedPacks(t *testing.T) {
	require := require.New(t)
	dbPath, contentDir, dataDir, db := seedBackupFixture(t)
	content := make([]byte, 40<<20)
	_, err := rand.Read(content)
	require.NoError(err)
	ref := writeLooseAttachment(t, contentDir, content)
	_, err = db.ExecContext(t.Context(), `INSERT INTO blobs (content_hash, storage_path, size, preview_hash, preview_path) VALUES (?, ?, ?, '', '')`, ref.Hash, ref.Hash[:2]+"/"+ref.Hash, ref.Size)
	require.NoError(err)
	opts := createOpts(dbPath, contentDir, dataDir, t.TempDir())
	opts.Jobs = 1
	r := initTestRepo(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancelOnAttachments := func(ev ProgressEvent) {
		if ev.Stage == ProgressStageAttachments && ev.Final {
			cancel()
		}
	}
	opts.Progress = cancelOnAttachments
	_, err = Create(ctx, r, newTestApp(), opts)
	require.Same(context.Canceled, err)
	latest, err := r.LatestSnapshot()
	require.NoError(err)
	require.Nil(latest)
	abandoned, err := r.LoadBlobIndex()
	require.NoError(err)
	require.NotEmpty(abandoned)
	var abandonedBytes int64
	for _, entry := range abandoned {
		abandonedBytes += int64(entry.StoredLen)
	}
	opts.Progress = nil
	retry, err := Create(t.Context(), r, newTestApp(), opts)
	require.NoError(err)
	indexData, err := os.ReadFile(r.Path(indexesDirName, retry.NewIndex+indexExt))
	require.NoError(err)
	retryEntries, err := DecodeIndex(indexData)
	require.NoError(err)
	for _, entry := range retryEntries {
		require.NotContains(abandoned, entry.Blob)
	}
	combined, err := r.LoadBlobIndex()
	require.NoError(err)
	control := initTestRepo(t)
	baseline, err := Create(t.Context(), control, newTestApp(), opts)
	require.NoError(err)
	controlIndex, err := control.LoadBlobIndex()
	require.NoError(err)
	require.Len(combined, len(controlIndex))
	for id := range controlIndex {
		require.Contains(combined, id)
	}
	require.Equal(baseline.BytesAdded-abandonedBytes, retry.BytesAdded)
	verified, err := Verify(t.Context(), r, newTestApp(), VerifyOptions{})
	require.NoError(err)
	require.Empty(verified.Problems)

	failingRepo := initTestRepo(t)
	wantErr := errors.New("injected index write failure")
	originalPublish := publishFile
	t.Cleanup(func() { publishFile = originalPublish })
	publishFile = func(path string, data []byte, options ...atomicfile.Option) error {
		if filepath.Dir(path) == failingRepo.Path(indexesDirName) {
			return wantErr
		}
		return originalPublish(path, data, options...)
	}
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	opts.Progress = cancelOnAttachments
	_, err = Create(ctx, failingRepo, newTestApp(), opts)
	require.ErrorIs(err, context.Canceled)
	require.ErrorIs(err, wantErr)
}

func TestCreateNoChanges(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	r := initTestRepo(t)
	dbPath, attachmentsDir, dataDir, _ := seedBackupFixture(t)
	cacheDir := t.TempDir()

	_, err := Create(t.Context(), r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)
	m2, err := Create(t.Context(), r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)
	// Only the tiny map/hash delta objects are new; no content re-uploaded.
	assert.Equal(int64(2), m2.Attachments.Blobs)
	assert.Len(m2.Attachments.Lists, 1, "no new list segment when nothing new")
}

// TestCreatePageSizeChangeForcesFullRecapture covers the case where the
// source DB is rebuilt at a different page size between snapshots (e.g. a
// VACUUM with a new PRAGMA page_size). The parent's page/hash-map chain is
// the old page size and can no longer be merged against; Create must fall
// back to a full re-capture instead of hard-erroring on every future run.
func TestCreatePageSizeChangeForcesFullRecapture(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	r := initTestRepo(t)
	dbPath, attachmentsDir, dataDir, db := seedBackupFixture(t)
	cacheDir := t.TempDir()

	m1, err := Create(t.Context(), r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)

	rebuildAtPageSize(t, db, 8192)

	m2, err := Create(t.Context(), r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, cacheDir))
	require.NoError(err)

	assert.Equal(m1.SnapshotID, m2.ParentID, "lineage still records the true parent snapshot")
	assert.Zero(m2.DB.MapChainDepth, "page-size mismatch forces a keyframe")
	assert.EqualValues(8192, m2.DB.PageSize)
	assert.NotEqual(m1.DB.PageSize, m2.DB.PageSize)

	// The new page map must be a self-contained keyframe: materializing it
	// with no parent chain involved still has to cover every page.
	known, err := r.LoadBlobIndex()
	require.NoError(err)
	fetch := func(id pack.BlobID) ([]byte, error) { return r.ReadBlob(known, id, nil, testPackExt) }
	loaded, err := r.LoadManifest(m2.SnapshotID)
	require.NoError(err)
	chain, err := r.PageMapChain(loaded)
	require.NoError(err)
	assert.Len(chain, 1, "keyframe chain is a single blob")
	full, err := MaterializePageMap(fetch, chain)
	require.NoError(err)
	assert.NoError(full.CheckCoverage())
}

// rebuildAtPageSize rewrites db's on-disk page size via VACUUM, mirroring
// what a `PRAGMA page_size=N; VACUUM;` maintenance pass does to a live
// application database. Page size can only change outside WAL mode, so this
// pins a single connection and toggles the journal mode around the vacuum.
func rebuildAtPageSize(t *testing.T, db *sql.DB, pageSize int) {
	t.Helper()
	require := require.New(t)
	t.Helper()
	conn, err := db.Conn(t.Context())
	require.NoError(err)
	defer func() { require.NoError(conn.Close()) }()

	_, err = conn.ExecContext(t.Context(), `PRAGMA journal_mode=DELETE`)
	require.NoError(err)
	_, err = conn.ExecContext(t.Context(), fmt.Sprintf(`PRAGMA page_size=%d`, pageSize))
	require.NoError(err)
	_, err = conn.ExecContext(t.Context(), `VACUUM`)
	require.NoError(err)
	_, err = conn.ExecContext(t.Context(), `PRAGMA journal_mode=WAL`)
	require.NoError(err)
}

func TestCreateHoldsExclusiveLock(t *testing.T) {
	require := require.New(t)
	r := initTestRepo(t)
	dbPath, attachmentsDir, dataDir, _ := seedBackupFixture(t)

	shared, err := r.AcquireSharedLock("verify", false)
	require.NoError(err)
	defer func() { require.NoError(shared.Release()) }()

	oldTimeout, oldPoll := sharedWaitTimeout, sharedWaitPoll
	sharedWaitTimeout, sharedWaitPoll = 200*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { sharedWaitTimeout, sharedWaitPoll = oldTimeout, oldPoll })

	_, err = Create(t.Context(), r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, t.TempDir()))
	require.ErrorIs(err, ErrRepoLocked)
}

func TestCreateCancelsWhileWaitingForSharedLock(t *testing.T) {
	require := require.New(t)
	r := initTestRepo(t)
	dbPath, attachmentsDir, dataDir, _ := seedBackupFixture(t)
	shared, err := r.AcquireSharedLock("verify", false)
	require.NoError(err)
	defer func() { require.NoError(shared.Release()) }()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Create(ctx, r, newTestApp(), createOpts(dbPath, attachmentsDir, dataDir, t.TempDir()))
		done <- err
	}()
	require.Eventually(func() bool {
		_, err := os.Stat(r.Path(locksDirName, exclusiveLockName))
		return err == nil
	}, 5*time.Second, 5*time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(err, context.Canceled)
	case <-time.After(2 * time.Second):
		require.FailNow("create did not cancel while the shared lock remained held")
	}
	_, err = os.Stat(r.Path(locksDirName, exclusiveLockName))
	require.ErrorIs(err, os.ErrNotExist, "the canceled create must release its exclusive claim")
}

// TestCreatePhasesHonorCancellation pins that the long capture phases
// observe context cancellation instead of running to completion: an
// already-canceled context must surface ctx.Err() from each phase without
// deadlocking its worker pipeline.
func TestCreatePhasesHonorCancellation(t *testing.T) {
	require := require.New(t)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	pageSize := uint32(4096)
	db := fakeDB(t, pageSize, 64)
	_, err := ScanPages(canceled, bytes.NewReader(db), pageSize, 64, nil, nil)
	require.ErrorIs(err, context.Canceled, "ScanPages")

	path := filepath.Join(t.TempDir(), "pages")
	require.NoError(os.WriteFile(path, db, 0o600))
	f, err := os.Open(path)
	require.NoError(err)
	defer func() { _ = f.Close() }()
	scan := &ScanResult{PageSize: pageSize, PageCount: 64, Dirty: []PageRange{{Start: 0, Count: 64}}}
	r := initTestRepo(t)
	appender := NewPackAppender(r, map[pack.BlobID]IndexEntry{}, pack.DefaultZstdLevel, nil, testPackExt)
	defer appender.Abort()
	_, err = storePageBlobs(canceled, f, scan, appender, 4, newProgressEmitter(nil))
	require.ErrorIs(err, context.Canceled, "storePageBlobs")

	dir := t.TempDir()
	ref := writeLooseAttachment(t, dir, []byte("attachment content"))
	capAppender := NewPackAppender(r, map[pack.BlobID]IndexEntry{}, pack.DefaultZstdLevel, nil, testPackExt)
	defer capAppender.Abort()
	_, err = CaptureAttachments(canceled, dir, []ContentRef{ref}, map[string]bool{}, capAppender, CaptureOptions{Jobs: 4})
	require.ErrorIs(err, context.Canceled, "CaptureAttachments")
}
