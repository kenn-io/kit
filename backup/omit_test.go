package backup

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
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
	db, err := sql.Open("sqlite3", path+"?_journal_mode=WAL")
	require.NoError(err)
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(t.Context(), fmt.Sprintf("PRAGMA page_size=%d; VACUUM;", pageSize)+frozenTestSchema+`
		INSERT INTO notes (created_at) VALUES ('2026-01-01T00:00:00Z');
		CREATE TABLE rows_kept (id INTEGER PRIMARY KEY, body TEXT, key TEXT);
		CREATE INDEX rows_kept_key ON rows_kept (key);
		CREATE TABLE keyed_kept (key TEXT PRIMARY KEY, body BLOB) WITHOUT ROWID;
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
		t.Run(fmt.Sprint(pageSize), func(t *testing.T) {
			require := require.New(t)
			path, db := seedOmitFixture(t, pageSize)
			repo := initTestRepo(t)
			app := &omittingApp{testApp: testApp{version: "test"}, tables: []string{"derived"}}
			opts := createOpts(path, t.TempDir(), filepath.Dir(path), t.TempDir())

			first, err := Create(t.Context(), repo, app, opts)
			require.NoError(err)
			require.Equal([]string{"derived"}, first.OmittedTables)
			require.Equal(omittedTablesManifestVersion, first.MinReaderVersion)

			_, err = db.ExecContext(t.Context(), `
				INSERT INTO rows_kept VALUES (601, 'added later', 'z');
				UPDATE derived SET body = 'DERIVED-TEXT again ' || body`)
			require.NoError(err)
			second, err := Create(t.Context(), repo, app, opts)
			require.NoError(err)
			verified, err := Verify(t.Context(), repo, app, VerifyOptions{})
			require.NoError(err)
			require.Empty(verified.Problems)

			_, err = Restore(t.Context(), repo, app, RestoreOptions{TargetDir: filepath.Join(t.TempDir(), "refused")})
			require.ErrorContains(err, "SkipIntegrityCheck")
			restored, err := Restore(t.Context(), repo, app, RestoreOptions{
				SnapshotID: second.SnapshotID, TargetDir: filepath.Join(t.TempDir(), "restored"), SkipIntegrityCheck: true,
			})
			require.NoError(err)
			content, err := os.ReadFile(restored.DBPath)
			require.NoError(err)
			require.NotContains(string(content), "DERIVED-TEXT")
			require.NotContains(string(content), "REMOVED-TEXT")

			usable := copyKeptTables(t, restored.DBPath)
			for _, query := range []string{
				"SELECT id, body || key FROM rows_kept ORDER BY id",
				"SELECT key, id FROM rows_kept INDEXED BY rows_kept_key ORDER BY key",
				"SELECT key, body FROM keyed_kept ORDER BY key",
			} {
				require.Equal(dumpTable(t, db, query), dumpTable(t, usable, query))
			}
			var integrity string
			require.NoError(usable.QueryRowContext(t.Context(), "PRAGMA integrity_check").Scan(&integrity))
			require.Equal("ok", integrity)
		})
	}
}

func rootPage(t *testing.T, db *sql.DB, name string) int64 {
	t.Helper()
	var page int64
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT rootpage FROM sqlite_master WHERE name = ?", name).Scan(&page))
	return page
}

func TestDamageDecidesByTable(t *testing.T) {
	// An interior page holds its last child at byte 8.
	const pageSize, lastChild = 4096, 8
	damage := func(t *testing.T, table string) (string, *sql.DB) {
		t.Helper()
		path, db := seedOmitFixture(t, pageSize)
		root, target := rootPage(t, db, table), rootPage(t, db, "keyed_kept")
		_, err := db.ExecContext(t.Context(), "PRAGMA wal_checkpoint(TRUNCATE)")
		require.NoError(t, err)
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		require.NoError(t, err)
		_, err = f.WriteAt(binary.BigEndian.AppendUint32(nil, uint32(target)), (root-1)*pageSize+lastChild)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		return path, db
	}
	app := &omittingApp{testApp: testApp{version: "test"}, tables: []string{"derived"}}

	t.Run("an omitted table that points into a kept one", func(t *testing.T) {
		require := require.New(t)
		path, db := damage(t, "derived")
		repo := initTestRepo(t)
		_, err := Create(t.Context(), repo, app, createOpts(path, t.TempDir(), filepath.Dir(path), t.TempDir()))
		require.NoError(err)
		restored, err := Restore(t.Context(), repo, app, RestoreOptions{
			TargetDir: filepath.Join(t.TempDir(), "restored"), SkipIntegrityCheck: true,
		})
		require.NoError(err)
		const query = "SELECT key, body FROM keyed_kept ORDER BY key"
		require.Equal(dumpTable(t, db, query), dumpTable(t, copyKeptTables(t, restored.DBPath), query))
	})
	t.Run("a kept table", func(t *testing.T) {
		path, _ := damage(t, "rows_kept")
		repo := initTestRepo(t)
		_, err := Create(t.Context(), repo, app, createOpts(path, t.TempDir(), filepath.Dir(path), t.TempDir()))
		require.ErrorContains(t, err, "twice")
		latest, err := repo.LatestSnapshot()
		require.NoError(t, err)
		assert.Nil(t, latest)
	})
}

func TestOmittingUnknownTableFails(t *testing.T) {
	path, _ := seedOmitFixture(t, 4096)
	app := &omittingApp{testApp: testApp{version: "test"}, tables: []string{"derived", "no_such_table"}}
	_, err := Create(t.Context(), initTestRepo(t), app, createOpts(path, t.TempDir(), filepath.Dir(path), t.TempDir()))
	require.ErrorContains(t, err, "no_such_table")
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
