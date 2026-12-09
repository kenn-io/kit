package sqlitevec_test

import (
	"context"
	"database/sql"
	"math"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"sync"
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
// afterwards and the survivors' slots are reused by documents added last.
func scanFixture(t *testing.T, docs int, ties bool) (*sql.DB, *sqlitevec.Store[int64, int64]) {
	t.Helper()
	ctx := t.Context()
	db, err := openSQLiteTestDB(t, filepath.Join(t.TempDir(), "vec.db"))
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
	for id := int64(docs + 1); id <= int64(docs+8); id++ {
		save(id)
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
			for _, limit := range []int{1, 5, 40, 200, 4095, 4096} {
				query := make(vector.Vector, scanDims)
				for i := range query {
					query[i] = float32(rng.NormFloat64())
				}
				sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanVec0)
				want := runReads(t, store, query, limit)
				sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanForce)
				got := runReads(t, store, query, limit)
				if !ties {
					assert.Equal(t, want.hits, got.hits, "limit %d", limit)
					assert.Equal(t, want.window.Hits, got.window.Hits, "limit %d", limit)
					assert.Equal(t, math.Float32bits(want.window.ProbeScore), math.Float32bits(got.window.ProbeScore), "limit %d", limit)
					assert.Equal(t, want.window.HasProbe, got.window.HasProbe, "limit %d", limit)
					assert.Equal(t, want.prefix.Hits, got.prefix.Hits, "limit %d", limit)
					for p := 1; p <= min(limit, 12); p++ {
						wantPrefix, wantOK := want.prefix.Prefix(p)
						gotPrefix, gotOK := got.prefix.Prefix(p)
						assert.Equal(t, wantOK, gotOK, "prefix %d of %d", p, limit)
						assert.Equal(t, wantPrefix, gotPrefix, "prefix %d of %d", p, limit)
					}
					continue
				}
				assertSameExceptCutTies(t, want.hits[0], got.hits[0], limit)
				assertSameExceptCutTies(t, want.window.Hits, got.window.Hits, limit)
				assert.Equal(t, want.window.HasProbe, got.window.HasProbe, "limit %d", limit)
			}
		})
	}
}

// assertSameExceptCutTies requires equal scores in order, and equal hits
// wherever the score is strictly inside the cut. Hits scoring the same as
// the last one may be different members of that equal-distance group.
func assertSameExceptCutTies(t *testing.T, want, got []vector.Hit[int64], limit int) {
	t.Helper()
	require.Len(t, got, len(want), "limit %d", limit)
	if len(want) == 0 {
		return
	}
	cut := want[len(want)-1].Score
	for i := range want {
		require.Equal(t, math.Float32bits(want[i].Score), math.Float32bits(got[i].Score), "limit %d rank %d", limit, i)
		if want[i].Score != cut {
			require.Equal(t, want[i], got[i], "limit %d rank %d", limit, i)
		}
	}
}

func TestScanOneChunkUsesVec0(t *testing.T) {
	ctx := t.Context()
	db, store := setup(t)
	_, err := db.ExecContext(ctx, `INSERT INTO messages (id, body) VALUES (1, 'a')`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	require.NoError(t, store.SaveVectors(ctx, 1, 1, nil, []vector.ChunkVector{{Vector: vector.Vector{1, 0, 0}}}))
	sqlitevec.AfterScanForTest(t, func() { assert.Fail(t, "a one-chunk index must not scan") })
	hits, err := store.QueryGeneration(ctx, 1, vector.Vector{1, 0, 0}, 5)
	require.NoError(t, err)
	assert.Len(t, hits, 1)
}

// TestScanZeroVectorMatchesVec0 puts a vector with no cosine distance in the
// index and reads windows that include and cut it: the scan defers to vec0, so
// each window returns exactly what vec0 returns.
func TestScanZeroVectorMatchesVec0(t *testing.T) {
	ctx := t.Context()
	_, store := scanFixture(t, 30, false)
	require.NoError(t, store.DeleteVectors(ctx, 1))
	require.NoError(t, store.SaveVectors(ctx, 1, 1, int64(0), []vector.ChunkVector{{Vector: make(vector.Vector, scanDims)}}))
	query := vector.Vector{1, 2, 3, 4, 5}
	for _, limit := range []int{1, 5, 100} {
		sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanVec0)
		want, wantErr := store.QueryGenerationWindow(ctx, 1, query, limit)
		sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanForce)
		got, gotErr := store.QueryGenerationWindow(ctx, 1, query, limit)
		assert.Equal(t, wantErr, gotErr, "limit %d", limit)
		assert.Equal(t, want, got, "limit %d", limit)
	}
}

func TestScanRowidsKeepIncreasing(t *testing.T) {
	ctx := t.Context()
	db, store := scanFixture(t, 20, false)
	rowids := func() (maxID int64) {
		require.NoError(t, db.QueryRowContext(ctx, `SELECT max(vec_rowid) FROM message_vectors_chunks`).Scan(&maxID))
		return maxID
	}
	before := rowids()
	require.NoError(t, store.DeleteVectors(ctx, 20))
	_, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO messages (id, body) VALUES (99, 'x')`)
	require.NoError(t, err)
	require.NoError(t, store.SaveVectors(ctx, 1, 99, int64(0), []vector.ChunkVector{{Vector: vector.Vector{1, 1, 1, 1, 1}}}))
	assert.Greater(t, rowids(), before, "a deleted slot's rowid is never reused")
}

// TestScanDropsRowsChangedAfterScan runs each write between the scan and the
// validating statement. Without the final freshness join the stale hit stays.
func TestScanDropsRowsChangedAfterScan(t *testing.T) {
	for name, write := range map[string]func(ctx context.Context, db *sql.DB, store *sqlitevec.Store[int64, int64]){
		"delete": func(ctx context.Context, db *sql.DB, store *sqlitevec.Store[int64, int64]) {
			require.NoError(t, store.DeleteVectors(ctx, 1))
			_, err := db.ExecContext(ctx, `DELETE FROM messages WHERE id = 1`)
			require.NoError(t, err)
		},
		"edit": func(ctx context.Context, db *sql.DB, _ *sqlitevec.Store[int64, int64]) {
			_, err := db.ExecContext(ctx, `UPDATE messages SET last_modified = 5 WHERE id = 1`)
			require.NoError(t, err)
		},
		"re-embed": func(ctx context.Context, _ *sql.DB, store *sqlitevec.Store[int64, int64]) {
			require.NoError(t, store.SaveVectors(ctx, 1, 1, int64(0), []vector.ChunkVector{{Vector: vector.Vector{-1, -2, -3, -4, -5}}}))
		},
		"retire": func(ctx context.Context, _ *sql.DB, store *sqlitevec.Store[int64, int64]) {
			require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: scanDims}, sqlitevec.StateRetired))
			require.NoError(t, store.Reclaim(ctx, 1))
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
			if name == "retire" {
				require.NoError(t, err)
				assert.Empty(t, window.Hits, "a reclaimed generation returns no hits")
				return
			}
			require.NoError(t, err)
			require.True(t, ran.Load())
			for _, h := range window.Hits {
				assert.NotEqual(t, int64(1), h.Doc, "document 1 changed after the scan")
			}
		})
	}
}

func TestScanSurvivesConcurrentWrites(t *testing.T) {
	ctx := t.Context()
	db, store := scanFixture(t, 60, false)
	sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanForce)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for id := int64(1); ; id = id%30 + 1 {
			select {
			case <-stop:
				return
			default:
			}
			_ = store.SaveVectors(ctx, 1, id, int64(0), []vector.ChunkVector{{Vector: vector.Vector{float32(id), 1, 1, 1, 1}}})
		}
	})
	for range 30 {
		window, err := store.QueryGenerationWindow(ctx, 1, vector.Vector{1, 1, 1, 1, 1}, 50)
		if err != nil && strings.Contains(err.Error(), "locked") {
			continue // rollback-journal readers lose to a writer; production uses WAL
		}
		if err != nil {
			close(stop)
			wg.Wait()
			require.NoError(t, err)
		}
		seen := map[[2]int64]bool{}
		for _, h := range window.Hits {
			key := [2]int64{h.Doc, int64(h.ChunkIndex)}
			assert.False(t, seen[key], "duplicate hit %v", key)
			seen[key] = true
		}
	}
	close(stop)
	wg.Wait()
	_ = db
}

func TestScanHelperBudget(t *testing.T) {
	ctx := t.Context()
	_, store := scanFixture(t, 60, false)
	before := sqlitevec.ScanHelpersFreeForTest()
	for range 5 {
		_, err := store.QueryGenerationWindow(ctx, 1, vector.Vector{1, 2, 3, 4, 5}, 20)
		require.NoError(t, err)
	}
	assert.Equal(t, before, sqlitevec.ScanHelpersFreeForTest(), "tokens return after reads")
}

func TestScanWithOneConnection(t *testing.T) {
	ctx := t.Context()
	db, store := scanFixture(t, 60, false)
	db.SetMaxOpenConns(1)
	_, err := store.QueryGeneration(ctx, 1, vector.Vector{1, 2, 3, 4, 5}, 20)
	require.NoError(t, err)
}

func TestScanCancelStopsWorkers(t *testing.T) {
	_, store := scanFixture(t, 60, false)
	sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanForce)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := store.QueryGeneration(ctx, 1, vector.Vector{1, 2, 3, 4, 5}, 20)
	require.ErrorIs(t, err, context.Canceled)
}

// TestCosineDistanceArithmetic compares the scan's distances to vec0's bit for
// bit on vectors whose float32 products round, so an extension update that
// changes the cosine arithmetic fails here.
func TestCosineDistanceArithmetic(t *testing.T) {
	ctx := t.Context()
	_, store := scanFixture(t, 40, false)
	query := vector.Vector{0.1, 1e-3, 3e5, -7.3, 0.333333}
	sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanVec0)
	want, err := store.QueryGenerationWindow(ctx, 1, query, 200)
	require.NoError(t, err)
	sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanForce)
	got, err := store.QueryGenerationWindow(ctx, 1, query, 200)
	require.NoError(t, err)
	require.NotEmpty(t, want.Hits)
	for i := range want.Hits {
		assert.Equal(t, math.Float32bits(want.Hits[i].Score), math.Float32bits(got.Hits[i].Score))
	}
}
