package sqlitevec_test

import (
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
// documents span many chunks. Documents 1..docs get 1-3 chunks from gen. Every
// seventh document is deleted afterwards, and those deleted slots are reused by
// documents added last.
func scanFixture(t *testing.T, docs, dims int, gen func(*rand.Rand) vector.Vector) (*sql.DB, *sqlitevec.Store[int64, int64]) {
	t.Helper()
	return scanFixtureAt(t, filepath.Join(t.TempDir(), "vec.db"), docs, dims, gen)
}

func normalVector(rng *rand.Rand) vector.Vector {
	v := make(vector.Vector, scanDims)
	for i := range v {
		v[i] = float32(rng.NormFloat64())
	}
	return v
}

// tiedVector draws each component from -1, 0 and 1, so vectors repeat inside
// and across documents.
func tiedVector(rng *rand.Rand) vector.Vector {
	v := make(vector.Vector, scanDims)
	for i := range v {
		v[i] = float32(rng.IntN(3) - 1)
	}
	if v[0] == 0 && v[1] == 0 {
		v[0] = 1
	}
	return v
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

func scanFixtureAt(t *testing.T, dsn string, docs, dims int, gen func(*rand.Rand) vector.Vector) (*sql.DB, *sqlitevec.Store[int64, int64]) {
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
	for _, tc := range []struct {
		name       string
		dims       int
		gen, query func(*rand.Rand) vector.Vector
	}{
		{name: "distinct", dims: scanDims, gen: normalVector, query: normalVector},
		{name: "ties", dims: scanDims, gen: tiedVector, query: normalVector},
		{name: "correlated 768", dims: 768, gen: correlatedVector(768), query: correlatedVector(768)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, store := scanFixture(t, 60, tc.dims, tc.gen)
			rng := rand.New(rand.NewPCG(3, 4))
			for _, limit := range []int{1, 5, 40, 4096} {
				query := tc.query(rng)
				full := vec0Neighbors(t, db, store, query)
				sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanForce)
				var scans atomic.Int32
				sqlitevec.AfterScanForTest(t, func() { scans.Add(1) })
				got := runReads(t, store, query, limit)
				require.Positive(t, scans.Load(), "limit %d: at least one read used the scan", limit)
				assertMatchesWithinBound(t, got, full, tc.dims, limit)
			}
		})
	}
}

func TestScanRescoresLargeWindowInBatches(t *testing.T) {
	db, store := scanFixture(t, 1800, scanDims, normalVector)
	db.SetMaxOpenConns(3)
	query := normalVector(rand.New(rand.NewPCG(5, 6)))
	want := vec0Neighbors(t, db, store, query)
	require.Greater(t, len(want), 1024)
	sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanForce)
	var scans atomic.Int32
	sqlitevec.AfterScanForTest(t, func() { scans.Add(1) })
	got, err := store.QueryGenerationWindow(t.Context(), 1, query, maxVec0Window-1)
	require.NoError(t, err)
	require.Equal(t, int32(1), scans.Load())
	assertMatchesWithinBound(t, got.Hits, want, scanDims, maxVec0Window-1)
}

func TestScanPreservesOrderBeyondDistanceBound(t *testing.T) {
	ctx := t.Context()
	db, store := scanFixture(t, 0, 2, func(*rand.Rand) vector.Vector { return vector.Vector{1, 1} })
	query := vector.Vector{0.037109941, -0.0512598}
	vectors := []vector.Vector{
		{-0.4660227, 0.57743943},
		{-0.46657556, 0.57812762},
	}
	for id := int64(1); id <= 10; id++ {
		_, err := db.ExecContext(ctx, `INSERT INTO messages (id, body) VALUES (?, 'x')`, id)
		require.NoError(t, err)
		v := vector.Vector{-query[0], -query[1]}
		if id <= int64(len(vectors)) {
			v = vectors[id-1]
		}
		require.NoError(t, store.SaveVectors(ctx, 1, id, int64(0), []vector.ChunkVector{{Vector: v}}))
	}
	full := vec0Neighbors(t, db, store, query)
	require.Len(t, full, 10)
	sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanForce)
	var scans atomic.Int32
	sqlitevec.AfterScanForTest(t, func() { scans.Add(1) })
	got := runReads(t, store, query, 1)
	assert.Equal(t, int32(3), scans.Load(), "each read used the parallel scan")
	assertMatchesWithinBound(t, got, full, 2, 1)
}

type vec0Neighbor struct {
	hit      vector.Hit[int64]
	distance float64
}

// vec0Neighbors returns every current neighbor in vec0's order with its raw
// distance. BuildCandidateQuery always reads through vec0.
func vec0Neighbors(t *testing.T, db *sql.DB, store *sqlitevec.Store[int64, int64], query vector.Vector) []vec0Neighbor {
	t.Helper()
	q, err := store.BuildCandidateQuery(t.Context(), db, 1, query, sqlitevec.CandidateQuery{CandidateLimit: maxVec0Window})
	require.NoError(t, err)
	neighbors, err := q.All(t.Context(), db, func(rows *sql.Rows) (vec0Neighbor, error) {
		var n vec0Neighbor
		if err := rows.Scan(&n.hit.Doc, &n.hit.ChunkIndex, &n.hit.Revision, &n.distance); err != nil {
			return n, err
		}
		var err error
		n.hit.Score, err = sqlitevec.ScoreFromDistance(n.distance)
		return n, err
	})
	require.NoError(t, err)
	return neighbors
}

// distanceBound is the most a scanned cosine distance may differ from vec0's.
func distanceBound(dims int) float64 {
	return 2 * float64(dims) * 0x1p-24
}

// assertMatchesWithinBound compares got with full, vec0's whole result in
// order. Each hit's score must be within distanceBound of vec0's score for the
// same hit, plus 2^-24 because scores are rounded to float32. A hit may come
// before one vec0 ranks ahead of it, or replace one inside vec0's top
// limit, only if their vec0 distances differ by at most distanceBound.
func assertMatchesWithinBound(t *testing.T, got []vector.Hit[int64], full []vec0Neighbor, dims, limit int) {
	t.Helper()
	require.Len(t, got, min(limit, len(full)), "limit %d", limit)
	bound := distanceBound(dims)
	pos := make([]int, len(full)) // each vec0 rank's position in got, len(got) when absent
	for j := range pos {
		pos[j] = len(got)
	}
	for i, hit := range got {
		j := slices.IndexFunc(full, func(n vec0Neighbor) bool { return sameHitIdentity(n.hit, hit) })
		require.GreaterOrEqual(t, j, 0, "limit %d rank %d: hit %v is absent from vec0's full result", limit, i, hit)
		require.Equal(t, len(got), pos[j], "limit %d rank %d: hit %v returned twice", limit, i, hit)
		pos[j] = i
		require.InDelta(t, full[j].hit.Score, hit.Score, bound+0x1p-24, "limit %d rank %d: hit %v", limit, i, hit)
	}
	for a := range full {
		for b := a + 1; b < len(full); b++ {
			if pos[b] < pos[a] {
				require.LessOrEqual(t, full[b].distance-full[a].distance, bound, "limit %d: vec0 rank %d came before rank %d", limit, b, a)
			}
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
	db, store := scanFixture(t, 0, scanDims, normalVector)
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
	for name, write := range map[string]func(t *testing.T, db *sql.DB, store *sqlitevec.Store[int64, int64]){
		"edit": func(t *testing.T, db *sql.DB, _ *sqlitevec.Store[int64, int64]) {
			t.Helper()
			_, err := db.ExecContext(t.Context(), `UPDATE messages SET last_modified = 5 WHERE id = 1`)
			require.NoError(t, err)
		},
		"re-embed": func(t *testing.T, _ *sql.DB, store *sqlitevec.Store[int64, int64]) {
			t.Helper()
			require.NoError(t, store.SaveVectors(t.Context(), 1, 1, int64(0), []vector.ChunkVector{{Vector: vector.Vector{-1, -2, -3, -4, -5}}}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db, store := scanFixture(t, 8, scanDims, normalVector)
			query := vector.Vector{1, 2, 3, 4, 5}
			sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanForce)
			sqlitevec.AfterScanForTest(t, func() { write(t, db, store) })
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
		name            string
		inMemory        bool
		oneConnection   bool
		zeroVector      bool
		denseCandidates bool
		scanMode        int32
		exhaustBudget   bool
	}{
		{name: "one connection", oneConnection: true},
		{name: "private memory", inMemory: true, scanMode: sqlitevec.ScanForce},
		{name: "zero vector", zeroVector: true, scanMode: sqlitevec.ScanForce},
		{name: "dense near ties", denseCandidates: true, scanMode: sqlitevec.ScanForce},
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
			docs, gen := 8, normalVector
			limit := 20
			if tc.denseCandidates {
				docs = 40
				limit = 1
				gen = func(*rand.Rand) vector.Vector { return vector.Vector{1, 2, 3, 4, 5} }
			}
			db, store := scanFixtureAt(t, dsn, docs, scanDims, gen)
			if tc.oneConnection {
				db.SetMaxOpenConns(1)
			}
			if tc.zeroVector {
				require.NoError(t, store.DeleteVectors(ctx, 1))
				require.NoError(t, store.SaveVectors(ctx, 1, 1, int64(0), []vector.ChunkVector{{Vector: make(vector.Vector, scanDims)}}))
			}
			query := vector.Vector{1, 2, 3, 4, 5}
			sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanVec0)
			want, wantErr := store.QueryGenerationWindow(ctx, 1, query, limit)
			sqlitevec.ForceScanPathForTest(t, tc.scanMode)
			var scans atomic.Int32
			sqlitevec.AfterScanForTest(t, func() { scans.Add(1) })
			got, gotErr := store.QueryGenerationWindow(ctx, 1, query, limit)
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
				_, err := store.QueryGenerationWindow(ctx, 1, query, 20)
				require.NoError(t, err)
				after, release := sqlitevec.HoldScanHelpersForTest(t)
				assert.Equal(t, budget, after, "helpers return after a normal read")
				release()
				assert.Equal(t, int32(1), scans.Load(), "scan when enough helpers are available")
			}
		})
	}
}
