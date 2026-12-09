package sqlitevec_test

import (
	"context"
	"database/sql"
	"math"
	"math/rand/v2"
	"path/filepath"
	"reflect"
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
			for _, limit := range []int{1, 5, 40, 4095, 4096} {
				query := make(vector.Vector, scanDims)
				for i := range query {
					query[i] = float32(rng.NormFloat64())
				}
				sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanVec0)
				allWant := runReads(t, store, query, maxVec0Window)
				want := runReads(t, store, query, limit)
				sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanForce)
				var scans atomic.Int32
				sqlitevec.AfterScanForTest(t, func() { scans.Add(1) })
				got := runReads(t, store, query, limit)
				require.Equal(t, int32(3), scans.Load(), "limit %d: each of the three reads ran the scan", limit)
				assertSameWithinStep(t, want.hits[0], got.hits[0], allWant.hits[0], limit)
				assertSameWithinStep(t, want.window.Hits, got.window.Hits, allWant.hits[0], limit)
				assert.Equal(t, want.window.HasProbe, got.window.HasProbe, "limit %d", limit)
				if want.window.HasProbe && got.window.HasProbe {
					assert.LessOrEqual(t, scoreSteps(want.window.ProbeScore, got.window.ProbeScore), uint32(1), "probe, limit %d", limit)
				}
				assertSameWithinStep(t, want.prefix.Hits, got.prefix.Hits, allWant.hits[0], limit)
				for p := 1; p <= min(limit, 12); p++ {
					wantPrefix, wantOK := want.prefix.Prefix(p)
					gotPrefix, gotOK := got.prefix.Prefix(p)
					require.Equal(t, wantOK, gotOK, "prefix %d of %d", p, limit)
					assertSameWithinStep(t, wantPrefix, gotPrefix, allWant.hits[0], limit)
				}
			}
		})
	}
}

// scoreSteps counts the float32 steps between two scores. Bit patterns map to
// an order-preserving integer so negative roundoff and signed zero compare
// correctly.
func scoreSteps(a, b float32) uint32 {
	key := func(f float32) int64 {
		bits := math.Float32bits(f)
		if bits&(1<<31) != 0 {
			return -int64(bits & 0x7fffffff)
		}
		return int64(bits)
	}
	d := key(a) - key(b)
	if d < 0 {
		d = -d
	}
	return uint32(d)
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
		require.LessOrEqual(t, scoreSteps(want[i].Score, got[i].Score), uint32(1), "limit %d rank %d", limit, i)
		if sameHitIdentity(want[i], got[i]) {
			continue
		}
		var gotVec0Score float32
		found := false
		for _, ref := range allWant {
			if sameHitIdentity(ref, got[i]) {
				gotVec0Score = ref.Score
				found = true
				break
			}
		}
		require.True(t, found, "limit %d rank %d: hit %v is absent from vec0's full result", limit, i, got[i])
		require.LessOrEqual(t, scoreSteps(want[i].Score, gotVec0Score), uint32(1), "limit %d rank %d: hit %v's vec0 score differs from vec0's %v by more than one step", limit, i, got[i], want[i])
	}
}

func sameHitIdentity(a, b vector.Hit[int64]) bool {
	return a.Doc == b.Doc &&
		a.ChunkIndex == b.ChunkIndex &&
		reflect.DeepEqual(a.Revision, b.Revision)
}

// TestScanZeroVectorMatchesVec0 puts a vector with no cosine distance in the
// index: the scan scores every slot, hits it, and defers to vec0, so the window
// returns exactly what vec0 returns.
func TestScanZeroVectorMatchesVec0(t *testing.T) {
	ctx := t.Context()
	_, store := scanFixture(t, 30, false)
	require.NoError(t, store.DeleteVectors(ctx, 1))
	require.NoError(t, store.SaveVectors(ctx, 1, 1, int64(0), []vector.ChunkVector{{Vector: make(vector.Vector, scanDims)}}))
	query := vector.Vector{1, 2, 3, 4, 5}
	const limit = 5
	sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanVec0)
	want, wantErr := store.QueryGenerationWindow(ctx, 1, query, limit)
	sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanForce)
	got, gotErr := store.QueryGenerationWindow(ctx, 1, query, limit)
	assert.Equal(t, wantErr, gotErr)
	assert.Equal(t, want, got)
}

func TestScanRowidsKeepIncreasing(t *testing.T) {
	ctx := t.Context()
	db, store := scanFixture(t, 20, false)
	rowids := func() (maxID int64) {
		require.NoError(t, db.QueryRowContext(ctx, `SELECT max(vec_rowid) FROM message_vectors_chunks`).Scan(&maxID))
		return maxID
	}
	before := rowids()
	// Document 28 was saved last, so it owns the maximum rowid.
	require.NoError(t, store.DeleteVectors(ctx, 28))
	_, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO messages (id, body) VALUES (99, 'x')`)
	require.NoError(t, err)
	require.NoError(t, store.SaveVectors(ctx, 1, 99, int64(0), []vector.ChunkVector{{Vector: vector.Vector{1, 1, 1, 1, 1}}}))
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
			for _, h := range window.Hits {
				assert.NotEqual(t, int64(1), h.Doc, "document 1 changed after the scan")
			}
		})
	}
}

func TestScanHelperBudget(t *testing.T) {
	ctx := t.Context()
	_, store := scanFixture(t, 60, false)
	before := sqlitevec.ScanHelpersFreeForTest()
	if before < 2 {
		t.Skipf("only %d helper tokens free; the scan needs two", before)
	}
	var scans atomic.Int32
	sqlitevec.AfterScanForTest(t, func() { scans.Add(1) })
	for range 5 {
		_, err := store.QueryGenerationWindow(ctx, 1, vector.Vector{1, 2, 3, 4, 5}, 20)
		require.NoError(t, err)
	}
	require.Equal(t, int32(5), scans.Load(), "every read acquired helpers and scanned")
	assert.Equal(t, before, sqlitevec.ScanHelpersFreeForTest(), "tokens return after reads")
}

func TestScanWithOneConnection(t *testing.T) {
	ctx := t.Context()
	db, store := scanFixture(t, 60, false)
	db.SetMaxOpenConns(1)
	var scans atomic.Int32
	sqlitevec.AfterScanForTest(t, func() { scans.Add(1) })
	_, err := store.QueryGeneration(ctx, 1, vector.Vector{1, 2, 3, 4, 5}, 20)
	require.NoError(t, err)
	assert.Zero(t, scans.Load(), "no connection is free for scan workers, so the read uses vec0")
}

// A private :memory: database gives every new connection its own empty
// database, so scan helpers must not open extra connections to it. With the
// default unlimited pool, reads must stay on vec0 and succeed.
func TestScanPrivateMemoryDefaultPool(t *testing.T) {
	ctx := t.Context()
	db, store := scanFixtureAt(t, ":memory:", 40, false)
	require.Zero(t, db.Stats().MaxOpenConnections, "default unlimited pool")
	sqlitevec.ForceScanPathForTest(t, sqlitevec.ScanForce)
	var scans atomic.Int32
	sqlitevec.AfterScanForTest(t, func() { scans.Add(1) })
	query := vector.Vector{1, 2, 3, 4, 5}

	hits, err := store.QueryGeneration(ctx, 1, query, 20)
	require.NoError(t, err)
	assert.NotEmpty(t, hits)
	window, err := store.QueryGenerationWindow(ctx, 1, query, 20)
	require.NoError(t, err)
	assert.NotEmpty(t, window.Hits)
	prefix, err := store.QueryGenerationPrefixWindow(ctx, 1, query, 20)
	require.NoError(t, err)
	assert.NotEmpty(t, prefix.Hits)
	assert.Zero(t, scans.Load(), "private in-memory reads stay on vec0")
}
