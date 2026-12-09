package sqlitevec_test

import (
	"context"
	"database/sql"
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
	return scanFixtureOf(t, dsn, docs, scanDims, func(rng *rand.Rand) vector.Vector {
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
	})
}

// correlatedVector is a shared direction plus noise of a random size, so
// cosine sums are large and many distances are close together.
func correlatedVector(dims int) func(*rand.Rand) vector.Vector {
	return func(rng *rand.Rand) vector.Vector {
		noise := rng.Float64() / 4
		v := make(vector.Vector, dims)
		for i := range v {
			v[i] = float32(1 + float64(i%7)/7 + noise*rng.NormFloat64())
		}
		return v
	}
}

func scanFixtureOf(t *testing.T, dsn string, docs, dims int, gen func(*rand.Rand) vector.Vector) (*sql.DB, *sqlitevec.Store[int64, int64]) {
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
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: dims}, sqlitevec.StateActive))
	rng := rand.New(rand.NewPCG(1, 2))
	save := func(id int64) {
		_, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO messages (id, body) VALUES (?, 'x')`, id)
		require.NoError(t, err)
		var chunks []vector.ChunkVector
		for c := range int(id%3) + 1 {
			chunks = append(chunks, vector.ChunkVector{ChunkIndex: c, Vector: gen(rng)})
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

func runReads(t *testing.T, store *sqlitevec.Store[int64, int64], query vector.Vector, limit int) []vector.Hit[int64] {
	t.Helper()
	ctx := t.Context()
	hits, err := store.QueryGeneration(ctx, 1, query, limit)
	require.NoError(t, err)
	// A window reads limit+1 raw neighbors, and vec0 refuses more than 4096.
	limit = min(limit, maxVec0Window-1)
	_, err = store.QueryGenerationWindow(ctx, 1, query, limit)
	require.NoError(t, err)
	_, err = store.QueryGenerationPrefixWindow(ctx, 1, query, limit)
	require.NoError(t, err)
	return hits
}

func TestScanMatchesVec0(t *testing.T) {
	normal := func(rng *rand.Rand) vector.Vector {
		v := make(vector.Vector, scanDims)
		for i := range v {
			v[i] = float32(rng.NormFloat64())
		}
		return v
	}
	for _, tc := range []struct {
		name  string
		dims  int
		ties  bool
		query func(*rand.Rand) vector.Vector
	}{
		{name: "distinct", dims: scanDims, query: normal},
		{name: "ties", dims: scanDims, ties: true, query: normal},
		{name: "correlated 768", dims: 768, query: correlatedVector(768)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var store *sqlitevec.Store[int64, int64]
			if tc.dims == scanDims {
				_, store = scanFixture(t, 60, tc.ties)
			} else {
				_, store = scanFixtureOf(t, filepath.Join(t.TempDir(), "vec.db"), 60, tc.dims, tc.query)
			}
			rng := rand.New(rand.NewPCG(3, 4))
			for _, limit := range []int{1, 5, 40, 4096} {
				query := tc.query(rng)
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
				assertMatchesWithinBound(t, want, got, allWant, tc.dims, limit)
			}
		})
	}
}

// assertMatchesWithinBound requires each hit's distance within 2*dims*2^-24 of
// vec0's. Hits whose vec0 distances are that close may swap places or cross the
// limit; all others keep vec0's order.
func assertMatchesWithinBound(t *testing.T, want, got, allWant []vector.Hit[int64], dims, limit int) {
	t.Helper()
	require.Len(t, got, len(want), "limit %d", limit)
	bound := 2 * float64(dims) * 0x1p-24
	// A score is 1-distance rounded to float32, which can add 2^-24 between
	// two scores in [-1, 1].
	scoreBound := bound + 0x1p-24
	ref := make([]float64, len(got)) // vec0's score for each returned hit
	returned := make([]bool, len(allWant))
	for i, hit := range got {
		j := slices.IndexFunc(allWant, func(w vector.Hit[int64]) bool { return sameHitIdentity(w, hit) })
		require.GreaterOrEqual(t, j, 0, "limit %d rank %d: hit %v is absent from vec0's full result", limit, i, hit)
		require.False(t, returned[j], "limit %d rank %d: hit %v returned twice", limit, i, hit)
		returned[j] = true
		ref[i] = float64(allWant[j].Score)
		require.InDelta(t, ref[i], float64(hit.Score), scoreBound, "limit %d rank %d: hit %v", limit, i, hit)
	}
	if len(got) == 0 {
		return
	}
	lowest := ref[0]
	for i, score := range ref {
		require.LessOrEqual(t, score, lowest+scoreBound, "limit %d rank %d: ranked after a hit vec0 puts clearly below it", limit, i)
		lowest = min(lowest, score)
	}
	for j, w := range allWant {
		if !returned[j] {
			require.LessOrEqual(t, float64(w.Score), lowest+scoreBound, "limit %d: left out %v, which vec0 puts clearly above a returned hit", limit, w)
		}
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
			sqlitevec.AfterScanForTest(t, func() { write(ctx, db, store) })
			window, err := store.QueryGenerationWindow(ctx, 1, query, 100)
			require.NoError(t, err)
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
		scanMode      int32
		exhaustBudget bool
	}{
		{name: "one connection", oneConnection: true},
		{name: "private memory", inMemory: true, scanMode: sqlitevec.ScanForce},
		{name: "zero vector", zeroVector: true, scanMode: sqlitevec.ScanForce},
		{name: "empty helper budget", exhaustBudget: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var budget int
			var release func()
			if tc.oneConnection || tc.exhaustBudget {
				budget, release = sqlitevec.HoldScanHelpersForTest(t)
				if budget < 2 {
					t.Skipf("only %d helpers are available; the scan needs two", budget)
				}
				if tc.oneConnection {
					release()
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
			sqlitevec.ForceScanPathForTest(t, tc.scanMode)
			if tc.inMemory {
				assert.Zero(t, db.Stats().MaxOpenConnections, "default unlimited pool")
			}
			var scans atomic.Int32
			sqlitevec.AfterScanForTest(t, func() { scans.Add(1) })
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
				before, release := sqlitevec.HoldScanHelpersForTest(t)
				assert.Equal(t, budget, before)
				release()
				_, err := store.QueryGenerationWindow(ctx, 1, query, 20)
				require.NoError(t, err)
				after, release := sqlitevec.HoldScanHelpersForTest(t)
				assert.Equal(t, before, after, "helpers return after a normal read")
				release()
				assert.Equal(t, int32(1), scans.Load(), "scan when enough helpers are available")
			}
		})
	}
}
