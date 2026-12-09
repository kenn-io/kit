package sqlitevec_test

import (
	"context"
	"database/sql"
	"math"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/sqlitevec"
)

const (
	scanDims      = 5
	maxVec0Window = 4096
)

// scanFixture builds a cosine generation of eight-slot chunks so a few dozen
// documents span many chunks. Documents 1..docs get 1-3 chunks. With ties,
// vectors repeat inside and across documents. Every seventh document is deleted
// afterwards, and those deleted slots are reused by documents added last.
func scanFixture(t *testing.T, docs int, ties bool) (*sql.DB, *sqlitevec.Store[int64, int64]) {
	t.Helper()
	return scanFixtureAt(t, filepath.Join(t.TempDir(), "vec.db"), docs, ties)
}

func scanFixtureAt(t *testing.T, dsn string, docs int, ties bool) (*sql.DB, *sqlitevec.Store[int64, int64]) {
	t.Helper()
	ctx := t.Context()
	db, err := openSQLiteTestDB(t, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	_, err = db.ExecContext(ctx, `CREATE TABLE messages (id INTEGER PRIMARY KEY, body TEXT, embed_gen INTEGER, last_modified INTEGER NOT NULL DEFAULT 0)`)
	require.NoError(t, err)
	store, err := sqlitevec.New[int64, int64](ctx, db, sqlitevec.Schema{
		DocsTable: "messages", IDColumn: "id", ContentColumn: "body", EmbedGenColumn: "embed_gen",
		RevisionColumn: "last_modified", VectorsPrefix: "message_vectors", VectorChunkSize: 8,
	})
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: scanDims}, sqlitevec.StateActive))
	rng := rand.New(rand.NewPCG(1, 2))
	vec := func() vector.Vector {
		v := make(vector.Vector, scanDims)
		for i := range v {
			if ties {
				v[i] = float32(rng.IntN(3) - 1)
			} else {
				v[i] = float32(rng.NormFloat64())
			}
		}
		if ties && v[0] == 0 && v[1] == 0 {
			v[0] = 1
		}
		return v
	}
	save := func(id int64) {
		_, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO messages (id, body) VALUES (?, 'x')`, id)
		require.NoError(t, err)
		var chunks []vector.ChunkVector
		for c := range int(id%3) + 1 {
			chunks = append(chunks, vector.ChunkVector{ChunkIndex: c, Vector: vec()})
		}
		require.NoError(t, store.SaveVectors(ctx, 1, id, int64(0), chunks))
	}
	for id := int64(1); id <= int64(docs); id++ {
		save(id)
	}
	for id := int64(7); id <= int64(docs); id += 7 {
		require.NoError(t, store.DeleteVectors(ctx, id))
		_, err := db.ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, id)
		require.NoError(t, err)
	}
	if docs > 0 {
		for id := int64(docs + 1); id <= int64(docs+8); id++ {
			save(id)
		}
	}
	return db, store
}

type scanResult struct {
	hits   [][]vector.Hit[int64]
	window sqlitevec.Window[int64]
	prefix sqlitevec.PrefixWindow[int64]
}

func runReads(t *testing.T, store *sqlitevec.Store[int64, int64], query vector.Vector, limit int) scanResult {
	t.Helper()
	ctx := t.Context()
	var out scanResult
	hits, err := store.QueryGeneration(ctx, 1, query, limit)
	require.NoError(t, err)
	out.hits = append(out.hits, hits)
	// A window reads limit+1 raw neighbors, and vec0 refuses more than 4096.
	limit = min(limit, maxVec0Window-1)
	out.window, err = store.QueryGenerationWindow(ctx, 1, query, limit)
	require.NoError(t, err)
	out.prefix, err = store.QueryGenerationPrefixWindow(ctx, 1, query, limit)
	require.NoError(t, err)
	return out
}

func TestScanMatchesVec0(t *testing.T) {
	for _, ties := range []bool{false, true} {
		name := map[bool]string{false: "distinct", true: "ties"}[ties]
		t.Run(name, func(t *testing.T) {
			_, store := scanFixture(t, 60, ties)
			rng := rand.New(rand.NewPCG(3, 4))
			for _, limit := range []int{1, 5, 40, 4096} {
				query := make(vector.Vector, scanDims)
				for i := range query {
					query[i] = float32(rng.NormFloat64())
				}
				sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanVec0)
				want := runReads(t, store, query, limit)
				allWant := want
				if limit < maxVec0Window {
					allWant = runReads(t, store, query, maxVec0Window)
				}
				sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanForce)
				var scans atomic.Int32
				sqlitevec.AfterScanForTest(t, func() { scans.Add(1) })
				got := runReads(t, store, query, limit)
				require.Equal(t, int32(3), scans.Load(), "limit %d: each of the three reads ran the scan", limit)
				assertSameWithinStep(t, want.hits[0], got.hits[0], allWant.hits[0], limit)
			}
		})
	}
}

// withinStep reports whether two scores are equal or adjacent float32 values.
func withinStep(a, b float32) bool {
	return a == b || math.Nextafter32(b, a) == a
}

// assertSameWithinStep requires each rank's score within one float32 step of
// vec0's. If the hit at a rank differs, its vec0 score must also be within one
// step of vec0's score for that rank.
func assertSameWithinStep(t *testing.T, want, got, allWant []vector.Hit[int64], limit int) {
	t.Helper()
	require.Len(t, got, len(want), "limit %d", limit)
	if len(want) == 0 {
		return
	}
	for i := range want {
		require.True(t, withinStep(want[i].Score, got[i].Score), "limit %d rank %d: score %v, vec0 %v", limit, i, got[i].Score, want[i].Score)
		if sameHitIdentity(want[i], got[i]) {
			continue
		}
		j := slices.IndexFunc(allWant, func(ref vector.Hit[int64]) bool { return sameHitIdentity(ref, got[i]) })
		require.GreaterOrEqual(t, j, 0, "limit %d rank %d: hit %v is absent from vec0's full result", limit, i, got[i])
		require.True(t, withinStep(want[i].Score, allWant[j].Score), "limit %d rank %d: hit %v's vec0 score differs from vec0's %v by more than one step", limit, i, got[i], want[i])
	}
}

func sameHitIdentity(a, b vector.Hit[int64]) bool {
	return a.Doc == b.Doc &&
		a.ChunkIndex == b.ChunkIndex &&
		reflect.DeepEqual(a.Revision, b.Revision)
}

func TestScanRowidsKeepIncreasing(t *testing.T) {
	ctx := t.Context()
	db, store := scanFixture(t, 0, false)
	save := func(id int64) {
		_, err := db.ExecContext(ctx, `INSERT INTO messages (id, body) VALUES (?, 'x')`, id)
		require.NoError(t, err)
		require.NoError(t, store.SaveVectors(ctx, 1, id, int64(0), []vector.ChunkVector{{Vector: vector.Vector{1, 1, 1, 1, 1}}}))
	}
	rowids := func() (maxID int64) {
		require.NoError(t, db.QueryRowContext(ctx, `SELECT max(vec_rowid) FROM message_vectors_chunks`).Scan(&maxID))
		return maxID
	}
	save(1)
	before := rowids()
	require.NoError(t, store.DeleteVectors(ctx, 1))
	_, err := db.ExecContext(ctx, `DELETE FROM messages WHERE id = 1`)
	require.NoError(t, err)
	save(2)
	assert.Greater(t, rowids(), before, "a deleted slot's rowid is never reused")
}

// TestScanDropsRowsChangedAfterScan runs each write between the scan and the
// validating statement. Without the final freshness join the stale hit stays.
func TestScanDropsRowsChangedAfterScan(t *testing.T) {
	for name, write := range map[string]func(ctx context.Context, db *sql.DB, store *sqlitevec.Store[int64, int64]){
		"edit": func(ctx context.Context, db *sql.DB, _ *sqlitevec.Store[int64, int64]) {
			_, err := db.ExecContext(ctx, `UPDATE messages SET last_modified = 5 WHERE id = 1`)
			require.NoError(t, err)
		},
		"re-embed": func(ctx context.Context, _ *sql.DB, store *sqlitevec.Store[int64, int64]) {
			require.NoError(t, store.SaveVectors(ctx, 1, 1, int64(0), []vector.ChunkVector{{Vector: vector.Vector{-1, -2, -3, -4, -5}}}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db, store := scanFixture(t, 30, false)
			query := vector.Vector{1, 2, 3, 4, 5}
			sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanForce)
			var ran atomic.Bool
			sqlitevec.AfterScanForTest(t, func() {
				if ran.CompareAndSwap(false, true) {
					write(ctx, db, store)
				}
			})
			window, err := store.QueryGenerationWindow(ctx, 1, query, 100)
			require.NoError(t, err)
			require.True(t, ran.Load(), "the write ran between the scan and the validating statement")
			require.NotEmpty(t, window.Hits, "unchanged documents remain visible")
			for _, h := range window.Hits {
				assert.NotEqual(t, int64(1), h.Doc, "document 1 changed after the scan")
			}
		})
	}
}

func TestScanFallsBackToVec0(t *testing.T) {
	for _, tc := range []struct {
		name          string
		inMemory      bool
		oneConnection bool
		zeroVector    bool
		forceScan     bool
		exhaustBudget bool
	}{
		{name: "one connection", oneConnection: true},
		{name: "private memory", inMemory: true, forceScan: true},
		{name: "zero vector", zeroVector: true, forceScan: true},
		{name: "empty helper budget", exhaustBudget: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.oneConnection || tc.exhaustBudget {
				free := sqlitevec.ScanHelpersFreeForTest()
				if free < 2 {
					t.Skipf("only %d helpers are available; the scan needs two", free)
				}
			}
			ctx := t.Context()
			dsn := filepath.Join(t.TempDir(), "vec.db")
			if tc.inMemory {
				dsn = ":memory:"
			}
			db, store := scanFixtureAt(t, dsn, 40, false)
			if tc.oneConnection {
				db.SetMaxOpenConns(1)
			}
			if tc.zeroVector {
				require.NoError(t, store.DeleteVectors(ctx, 1))
				require.NoError(t, store.SaveVectors(ctx, 1, 1, int64(0), []vector.ChunkVector{{Vector: make(vector.Vector, scanDims)}}))
			}
			query := vector.Vector{1, 2, 3, 4, 5}
			sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanVec0)
			want, wantErr := store.QueryGenerationWindow(ctx, 1, query, 20)
			if tc.forceScan {
				sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanForce)
			} else {
				sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanAuto)
			}
			if tc.inMemory {
				assert.Zero(t, db.Stats().MaxOpenConnections, "default unlimited pool")
			}
			var scans atomic.Int32
			sqlitevec.AfterScanForTest(t, func() { scans.Add(1) })
			var release func()
			if tc.exhaustBudget {
				release = sqlitevec.HoldScanHelpersForTest(t)
			}
			got, gotErr := store.QueryGenerationWindow(ctx, 1, query, 20)
			if release != nil {
				release()
			}
			assert.Equal(t, wantErr, gotErr)
			if !tc.zeroVector {
				require.NoError(t, gotErr)
			}
			assert.Equal(t, want, got)
			assert.Zero(t, scans.Load(), "the read used vec0")
			if tc.exhaustBudget {
				before := sqlitevec.ScanHelpersFreeForTest()
				_, err := store.QueryGenerationWindow(ctx, 1, query, 20)
				require.NoError(t, err)
				assert.Equal(t, before, sqlitevec.ScanHelpersFreeForTest(), "helpers return after a normal read")
				assert.Equal(t, int32(1), scans.Load(), "scan when enough helpers are available")
			}
		})
	}
}
