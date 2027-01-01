package backup

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type omittingApp struct {
	testApp

	tables []string
}

func (a *omittingApp) FrozenView(s *FrozenSession) FrozenView {
	return &omittingView{FrozenView: a.testApp.FrozenView(s), tables: a.tables}
}

type omittingView struct {
	FrozenView

	tables []string
}

func (v *omittingView) OmittedTables(context.Context) ([]string, error) { return v.tables, nil }

// seedOmitFixture fills a database with every kind of page that the walk must
// follow, next to a derived table and free pages that hold recognizable text.
func seedOmitFixture(t *testing.T, pageSize int) (string, *sql.DB) {
	t.Helper()
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "app.db")
	db, err := sql.Open("sqlite3", path)
	require.NoError(err)
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(t.Context(), fmt.Sprintf("PRAGMA page_size=%d; PRAGMA journal_mode=WAL;", pageSize)+frozenTestSchema+`
		INSERT INTO notes (created_at) VALUES ('2026-01-01T00:00:00Z');
		CREATE TABLE rows_kept (id INTEGER PRIMARY KEY, body TEXT, key TEXT);
		CREATE INDEX rows_kept_key ON rows_kept (key);
		CREATE TABLE keyed_kept (key TEXT PRIMARY KEY, body BLOB) WITHOUT ROWID;
		CREATE TABLE long_kept (body BLOB);
		INSERT INTO long_kept VALUES (printf('%05000d', 7));
		CREATE TABLE plain_kept (body TEXT);
		CREATE TABLE derived (id INTEGER PRIMARY KEY, body TEXT);
		CREATE INDEX derived_body ON derived (body);
		CREATE TABLE removed (id INTEGER PRIMARY KEY, body TEXT);
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 600)
		INSERT INTO rows_kept SELECT i, 'kept ' || hex(zeroblob(i * i % 9000)), printf('%0*d', i % 700 + 1, i) FROM n;
		INSERT INTO keyed_kept SELECT key, body FROM rows_kept;
		INSERT INTO derived SELECT id, 'DERIVED-TEXT ' || body FROM rows_kept;
		INSERT INTO removed SELECT id, 'REMOVED-TEXT ' || body FROM rows_kept;
		DROP TABLE removed;`)
	require.NoError(err)
	return path, db
}

// copyKeptTables does what TableOmitter asks of an application after a restore.
func copyKeptTables(t *testing.T, restored string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", restored)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	usable := filepath.Join(t.TempDir(), "usable.db")
	_, err = db.ExecContext(t.Context(), "PRAGMA writable_schema=ON; DELETE FROM sqlite_schema WHERE tbl_name = 'derived'")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "PRAGMA writable_schema=RESET; VACUUM INTO '"+usable+"'")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	db, err = sql.Open("sqlite3", usable)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func dumpTable(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), query)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var key, body string
		require.NoError(t, rows.Scan(&key, &body))
		out = append(out, key+"="+body)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestOmittedTablesAreNotStored(t *testing.T) {
	for _, pageSize := range []int{512, 4096, 65536} {
		t.Run(strconv.Itoa(pageSize), func(t *testing.T) {
			require := require.New(t)
			path, db := seedOmitFixture(t, pageSize)
			repo := initTestRepo(t)
			app := &omittingApp{version: "test", tables: []string{"derived"}}
			opts := createOpts(path, t.TempDir(), filepath.Dir(path), t.TempDir())

			first, err := Create(t.Context(), repo, app, opts)
			require.NoError(err)
			require.Equal([]string{"derived"}, first.OmittedTables)
			require.Equal(omittedTablesManifestVersion, first.MinReaderVersion)
			require.EqualValues(pageSize, first.DB.PageSize)

			_, err = db.ExecContext(t.Context(), `
				INSERT INTO rows_kept VALUES (601, 'added later', 'z');
				UPDATE derived SET body = 'DERIVED-TEXT again ' || body`)
			require.NoError(err)
			second, err := Create(t.Context(), repo, app, opts)
			require.NoError(err)
			verified, err := Verify(t.Context(), repo, app, VerifyOptions{})
			require.NoError(err)
			require.Empty(verified.Problems)

			_, err = Restore(t.Context(), repo, app, RestoreOptions{TargetDir: filepath.Join(t.TempDir(), "refused"), SkipIntegrityCheck: true})
			require.ErrorContains(err, "AllowOmittedTables")
			restored, err := Restore(t.Context(), repo, app, RestoreOptions{
				SnapshotID: second.SnapshotID, TargetDir: filepath.Join(t.TempDir(), "restored"), AllowOmittedTables: true,
			})
			require.NoError(err)
			require.Equal([]string{"derived"}, restored.OmittedTables)
			content, err := os.ReadFile(restored.DBPath)
			require.NoError(err)
			require.NotContains(string(content), "DERIVED-TEXT")
			require.NotContains(string(content), "REMOVED-TEXT")

			usable := copyKeptTables(t, restored.DBPath)
			for _, query := range []string{
				"SELECT id, body || key FROM rows_kept ORDER BY id",
				"SELECT key, id FROM rows_kept INDEXED BY rows_kept_key ORDER BY key",
				"SELECT key, body FROM keyed_kept ORDER BY key",
				"SELECT rowid, body FROM long_kept",
				"SELECT name, sql FROM sqlite_schema WHERE tbl_name <> 'derived' ORDER BY name",
			} {
				require.Equal(dumpTable(t, db, query), dumpTable(t, usable, query))
			}
			var integrity string
			require.NoError(usable.QueryRowContext(t.Context(), "PRAGMA integrity_check").Scan(&integrity))
			require.Equal("ok", integrity)
		})
	}
}

func tableRoot(t *testing.T, db *sql.DB, name string) int64 {
	t.Helper()
	var page int64
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT rootpage FROM sqlite_master WHERE name = ?", name).Scan(&page))
	return page
}

const (
	fixturePageSize = 4096
	// Offsets in the header of a b-tree page.
	cellCount, lastChild = 3, 8
)

// damageFixture returns a fixture whose file one function changed behind
// SQLite's back. at is the offset of a page in the file.
func damageFixture(t *testing.T, change func(db *sql.DB, file *os.File, at func(page int64) int64)) (string, *sql.DB) {
	t.Helper()
	path, db := seedOmitFixture(t, fixturePageSize)
	_, err := db.ExecContext(t.Context(), "PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoError(t, err)
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	change(db, f, func(page int64) int64 { return (page - 1) * fixturePageSize })
	require.NoError(t, f.Close())
	return path, db
}

func readUint(t *testing.T, f *os.File, off int64, size int) int64 {
	t.Helper()
	buf := make([]byte, 8)
	_, err := f.ReadAt(buf[8-size:], off)
	require.NoError(t, err)
	return int64(binary.BigEndian.Uint64(buf))
}

func writeUint(t *testing.T, f *os.File, off int64, size int, value int64) {
	t.Helper()
	_, err := f.WriteAt(binary.BigEndian.AppendUint64(nil, uint64(value))[8-size:], off)
	require.NoError(t, err)
}

// Every case hides rows that are still in the file, or could. Without an error,
// the snapshot would leave those rows out.
func TestDamageFailsTheBackup(t *testing.T) {
	type change = func(t *testing.T, db *sql.DB, f *os.File, at func(int64) int64)
	setLastChild := func(table string, target func(t *testing.T, db *sql.DB) int64) change {
		return func(t *testing.T, db *sql.DB, f *os.File, at func(int64) int64) {
			t.Helper()
			writeUint(t, f, at(tableRoot(t, db, table))+lastChild, 4, target(t, db))
		}
	}
	countOneLess := func(table string) change {
		return func(t *testing.T, db *sql.DB, f *os.File, at func(int64) int64) {
			t.Helper()
			count := at(tableRoot(t, db, table)) + cellCount
			writeUint(t, f, count, 2, readUint(t, f, count, 2)-1)
		}
	}
	// oldRoot writes back the root page from before statement, as if the disk
	// had lost that write.
	oldRoot := func(table, statement string) change {
		return func(t *testing.T, db *sql.DB, f *os.File, at func(int64) int64) {
			t.Helper()
			page := make([]byte, fixturePageSize)
			_, err := f.ReadAt(page, at(tableRoot(t, db, table)))
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), statement)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), "PRAGMA wal_checkpoint(TRUNCATE)")
			require.NoError(t, err)
			_, err = f.WriteAt(page, at(tableRoot(t, db, table)))
			require.NoError(t, err)
		}
	}
	for name, test := range map[string]struct {
		change  change
		message string
	}{
		"a page of another table as child": {setLastChild("rows_kept", func(t *testing.T, db *sql.DB) int64 {
			t.Helper()
			return tableRoot(t, db, "notes")
		}), "twice"},
		"an omitted table that points into a kept one": {setLastChild("derived", func(t *testing.T, db *sql.DB) int64 {
			t.Helper()
			return tableRoot(t, db, "keyed_kept")
		}), "twice"},
		"a lost branch": {countOneLess("rows_kept"), "do not fill"},
		"a lost branch of a table without row IDs": {countOneLess("keyed_kept"), "do not fill"},
		"a lost branch of an omitted table":        {countOneLess("derived"), "do not fill"},
		"a value that continues after its end": {func(t *testing.T, db *sql.DB, f *os.File, at func(int64) int64) {
			t.Helper()
			// The only cell ends the page, and the number of its next page ends the cell.
			next := readUint(t, f, at(tableRoot(t, db, "long_kept")+1)-4, 4)
			writeUint(t, f, at(next), 4, next)
		}, "continues a value"},
		"a page that is also free": {func(t *testing.T, db *sql.DB, f *os.File, at func(int64) int64) {
			t.Helper()
			writeUint(t, f, freeListOffset, 4, tableRoot(t, db, "rows_kept"))
		}, "twice"},
		"a lost write to a table without indexes": {oldRoot("plain_kept", `
			WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 25)
			INSERT INTO plain_kept SELECT hex(zeroblob(1000)) FROM n`), "belong to no table"},
	} {
		t.Run(name, func(t *testing.T) {
			path, _ := damageFixture(t, func(db *sql.DB, f *os.File, at func(int64) int64) { test.change(t, db, f, at) })
			repo := initTestRepo(t)
			app := &omittingApp{version: "test", tables: []string{"derived"}}
			_, err := Create(t.Context(), repo, app, createOpts(path, t.TempDir(), filepath.Dir(path), t.TempDir()))
			require.ErrorContains(t, err, test.message)
			latest, err := repo.LatestSnapshot()
			require.NoError(t, err)
			assert.Nil(t, latest)
		})
	}
}

// Deletes and updates leave free blocks and lost bytes in pages. SQLite finds
// such a database healthy, so a backup must accept it.
func TestOmittingAcceptsAFragmentedDatabase(t *testing.T) {
	path, db := seedOmitFixture(t, 1024)
	random := rand.New(rand.NewPCG(1, 2))
	app := &omittingApp{version: "test", tables: []string{"derived"}}
	repo := initTestRepo(t)
	opts := createOpts(path, t.TempDir(), filepath.Dir(path), t.TempDir())
	for range 5 {
		for range 300 {
			id, size := random.IntN(600)+1, random.IntN(60)
			for _, statement := range []string{
				"DELETE FROM rows_kept WHERE id = ?1 + 300 AND ?2 % 3 = 0",
				"UPDATE rows_kept SET body = hex(zeroblob(?2)), key = ?1 || hex(zeroblob(?2 / 2)) WHERE id = ?1",
				"UPDATE keyed_kept SET body = zeroblob(?2 * ?2) WHERE key = printf('%0*d', ?1 % 700 + 1, ?1)",
				"INSERT OR IGNORE INTO rows_kept VALUES (?1 * 7, hex(zeroblob(?2)), ?2)",
			} {
				_, err := db.ExecContext(t.Context(), statement, id, size)
				require.NoError(t, err)
			}
		}
		var check string
		require.NoError(t, db.QueryRowContext(t.Context(), "PRAGMA integrity_check").Scan(&check))
		require.Equal(t, "ok", check)
		_, err := Create(t.Context(), repo, app, opts)
		require.NoError(t, err)
	}
}

func TestDeltaOfASnapshotWithOmittedTablesNeedsTheSameReader(t *testing.T) {
	path, db := seedOmitFixture(t, 4096)
	repo := initTestRepo(t)
	app := &omittingApp{version: "test", tables: []string{"derived"}}
	opts := createOpts(path, t.TempDir(), filepath.Dir(path), t.TempDir())
	_, err := Create(t.Context(), repo, app, opts)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "DROP TABLE derived; VACUUM")
	require.NoError(t, err)
	app.tables = nil
	second, err := Create(t.Context(), repo, app, opts)
	require.NoError(t, err)
	require.Positive(t, second.DB.MapChainDepth)
	assert.Empty(t, second.OmittedTables)
	assert.Equal(t, omittedTablesManifestVersion, second.MinReaderVersion)

	second.MinReaderVersion = MinReaderVersion
	second.OmittedTables = []string{"derived"}
	_, err = repo.WriteManifest(second)
	require.ErrorContains(t, err, "omitted tables require")
}

func TestOmittingUnknownTableFails(t *testing.T) {
	path, _ := seedOmitFixture(t, 4096)
	app := &omittingApp{version: "test", tables: []string{"derived", "no_such_table"}}
	_, err := Create(t.Context(), initTestRepo(t), app, createOpts(path, t.TempDir(), filepath.Dir(path), t.TempDir()))
	require.ErrorContains(t, err, "no_such_table")
}

func TestOmittingFromAnAutoVacuumDatabaseFails(t *testing.T) {
	path, db := seedOmitFixture(t, 4096)
	_, err := db.ExecContext(t.Context(), "PRAGMA journal_mode=DELETE; PRAGMA auto_vacuum=INCREMENTAL; VACUUM; PRAGMA journal_mode=WAL")
	require.NoError(t, err)
	app := &omittingApp{version: "test", tables: []string{"derived"}}
	_, err = Create(t.Context(), initTestRepo(t), app, createOpts(path, t.TempDir(), filepath.Dir(path), t.TempDir()))
	require.ErrorContains(t, err, "auto-vacuum")
}

func TestPageOfTheFileLocksIsNeverUsed(t *testing.T) {
	const pageSize, lockPage = 65536, 1<<30/65536 + 1
	w := newPageWalker(nil, pageSize, 0, lockPage+1)
	require.ErrorContains(t, w.claim(lockPage), "twice")
	require.NoError(t, w.claim(lockPage-1))
	require.NoError(t, w.claim(lockPage+1))
	require.EqualValues(t, 3, w.found.len(), "the lock page counts as known")
	require.EqualValues(t, 0, newPageWalker(nil, pageSize, 0, lockPage-1).found.len())
}

func TestKeptPagesReader(t *testing.T) {
	const pageSize = 64
	file := bytes.Repeat([]byte("x"), 4*pageSize)
	keep := newPageSet(4)
	keep.add(0)
	keep.add(2)
	want := bytes.Clone(file)
	clear(want[freeListOffset:freeListEnd])
	clear(want[pageSize : 2*pageSize])
	clear(want[3*pageSize:])
	reader := &keptPagesReader{file: bytes.NewReader(file), pageSize: pageSize, keep: keep}
	for _, off := range []int{0, 1, 35, 50, 100} {
		buf := make([]byte, len(file)-off-1)
		_, err := reader.ReadAt(buf, int64(off))
		require.NoError(t, err)
		assert.Equal(t, want[off:len(want)-1], buf, "offset %d", off)
	}
}
