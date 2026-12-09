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
			var db *sql.DB
			var store *sqlitevec.Store[int64, int64]
			if tc.dims == scanDims {
				db, store = scanFixture(t, 60, tc.ties)
			} else {
				db, store = scanFixtureOf(t, filepath.Join(t.TempDir(), "vec.db"), 60, tc.dims, tc.query)
			}
			rng := rand.New(rand.NewPCG(3, 4))
			// closeCutoff picks a limit that separates two rows within the bound.
			const closeCutoff = 0
			for _, limit := range []int{1, 5, 40, closeCutoff, 4096} {
				query := tc.query(rng)
				sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanVec0)
				full := vec0Neighbors(t, db, store, query)
				if limit == closeCutoff {
					for i := 1; i < len(full) && limit == closeCutoff; i++ {
						if full[i].distance-full[i-1].distance <= distanceBound(tc.dims) {
							limit = i
						}
					}
					if tc.name == "distinct" {
						require.Equal(t, closeCutoff, limit, "distinct rows are all farther apart than the bound")
						continue
					}
					require.NotEqual(t, closeCutoff, limit, "the fixture has two rows within the bound")
				}
				want := runReads(t, store, query, limit)
				sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanForce)
				var scans atomic.Int32
				sqlitevec.AfterScanForTest(t, func() { scans.Add(1) })
				got := runReads(t, store, query, limit)
				require.Equal(t, int32(3), scans.Load(), "limit %d: each of the three reads ran the scan", limit)
				assertMatchesWithinBound(t, want, got, full, tc.dims, limit)
			}
		})
	}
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
// order. Two hits may be in the opposite order from vec0 only if their vec0
// distances differ by at most distanceBound. A hit from outside vec0's top
// len(want) may replace one inside it only if those two are that close. Each
// hit's score must be within the bound of vec0's score for the same hit, plus
// 2^-24 because scores are rounded to float32.
func assertMatchesWithinBound(t *testing.T, want, got []vector.Hit[int64], full []vec0Neighbor, dims, limit int) {
	t.Helper()
	require.Len(t, got, len(want), "limit %d", limit)
	bound := distanceBound(dims)
	ranks := make([]int, len(got)) // vec0's rank of each returned hit
	returned := make([]bool, len(full))
	for i, hit := range got {
		j := slices.IndexFunc(full, func(n vec0Neighbor) bool { return sameHitIdentity(n.hit, hit) })
		require.GreaterOrEqual(t, j, 0, "limit %d rank %d: hit %v is absent from vec0's full result", limit, i, hit)
		require.False(t, returned[j], "limit %d rank %d: hit %v returned twice", limit, i, hit)
		returned[j] = true
		ranks[i] = j
		require.InDelta(t, full[j].hit.Score, hit.Score, bound+0x1p-24, "limit %d rank %d: hit %v", limit, i, hit)
	}
	for i, earlier := range ranks {
		for _, later := range ranks[i+1:] {
			if earlier > later {
				require.LessOrEqual(t, full[earlier].distance-full[later].distance, bound, "limit %d: vec0 ranks %d and %d swapped", limit, later, earlier)
			}
		}
	}
	for _, in := range ranks {
		if in < len(want) {
			continue
		}
		for out := range want {
			if !returned[out] {
				require.LessOrEqual(t, full[in].distance-full[out].distance, bound, "limit %d: vec0 rank %d replaced rank %d", limit, in, out)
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
