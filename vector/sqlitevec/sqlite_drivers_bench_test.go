//go:build !windows && cgo

package sqlitevec_test

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	cgosqlitevec "github.com/asg017/sqlite-vec-go-bindings/cgo"
	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
	_ "modernc.org/sqlite/vec"

	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/sqlitevec"
)

type sqliteDriverBench struct {
	name       string
	driverName string
	setup      func()
}

var sqliteDriverBenches = []sqliteDriverBench{
	{name: "modernc", driverName: "sqlite"},
	{name: "mattn", driverName: "sqlite3", setup: cgosqlitevec.Auto},
}

func BenchmarkSQLiteDriverQueryGeneration(b *testing.B) {
	for _, driver := range sqliteDriverBenches {
		b.Run(driver.name, func(b *testing.B) {
			require := require.New(b)
			ctx := b.Context()
			_, store := setupBenchmarkStore(b, driver, 1000, 16)
			query := benchVector(0, 16)

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				hits, err := store.QueryGeneration(ctx, int64(1), query, 10)
				if err != nil {
					b.StopTimer()
					require.NoError(err)
				}
				if len(hits) == 0 {
					b.StopTimer()
					require.NotEmpty(hits)
				}
			}
		})
	}
}

func BenchmarkSQLiteDriverSaveVectors(b *testing.B) {
	for _, driver := range sqliteDriverBenches {
		b.Run(driver.name, func(b *testing.B) {
			require := require.New(b)
			ctx := b.Context()
			documents := 1000
			_, store := setupBenchmarkStore(b, driver, documents, 16)

			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				doc := int64(i%documents + 1)
				err := store.SaveVectors(ctx, int64(1), doc, nil, []vector.ChunkVector{{ChunkIndex: 0, Vector: benchVector(i, 16)}})
				if err != nil {
					b.StopTimer()
					require.NoError(err)
				}
			}
		})
	}
}

func setupBenchmarkStore(b *testing.B, driver sqliteDriverBench, documents, dimensions int) (*sql.DB, *sqlitevec.Store[int64, int64]) {
	b.Helper()
	require := require.New(b)
	ctx := b.Context()
	if driver.setup != nil {
		driver.setup()
	}

	db, err := sql.Open(driver.driverName, filepath.Join(b.TempDir(), "bench.db"))
	require.NoError(err)
	b.Cleanup(func() { require.NoError(db.Close()) })
	db.SetMaxOpenConns(1)

	_, err = db.ExecContext(ctx, `CREATE TABLE messages (id INTEGER PRIMARY KEY, body TEXT, embed_gen INTEGER)`)
	require.NoError(err)

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(err)
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO messages (id, body) VALUES (?, ?)`)
	require.NoError(err)
	defer stmt.Close()
	for i := 1; i <= documents; i++ {
		_, err = stmt.ExecContext(ctx, i, fmt.Sprintf("document %d", i))
		require.NoError(err)
	}
	require.NoError(stmt.Close())
	require.NoError(tx.Commit())

	store, err := sqlitevec.New[int64, int64](ctx, db, sqlitevec.Schema{
		DocsTable:      "messages",
		IDColumn:       "id",
		ContentColumn:  "body",
		EmbedGenColumn: "embed_gen",
		VectorsPrefix:  "message_vectors",
	})
	require.NoError(err)
	require.NoError(store.EnsureGeneration(ctx, int64(1), vector.Generation{Model: "bench", Dimensions: dimensions}, sqlitevec.StateActive))

	for i := 1; i <= documents; i++ {
		err = store.SaveVectors(ctx, int64(1), int64(i), nil, []vector.ChunkVector{{ChunkIndex: 0, Vector: benchVector(i, dimensions)}})
		require.NoError(err)
	}
	return db, store
}

func benchVector(seed, dimensions int) vector.Vector {
	out := make(vector.Vector, dimensions)
	for i := range out {
		out[i] = float32((seed*(i+3))%17 + 1)
	}
	return out
}

func BenchmarkSQLiteDriverPendingCursor(b *testing.B) {
	for _, driver := range sqliteDriverBenches {
		b.Run(driver.name, func(b *testing.B) {
			for _, covered := range []int{1000, 10000, 100000} {
				b.Run(fmt.Sprintf("covered=%d", covered), func(b *testing.B) {
					ctx := b.Context()
					db, store := setupBenchmarkStore(b, driver, 0, 3)
					_, err := db.ExecContext(ctx, `WITH RECURSIVE ids(id) AS (VALUES(1) UNION ALL SELECT id+1 FROM ids WHERE id < ?) INSERT INTO messages (id, body, embed_gen) SELECT id, 'document', 1 FROM ids`, covered+128)
					require.NoError(b, err)
					_, err = db.ExecContext(ctx, `INSERT INTO message_vectors_stamps (ordinal, doc_key) SELECT 1, id FROM messages WHERE id <= ?`, covered)
					require.NoError(b, err)
					for _, cursor := range []bool{false, true} {
						b.Run(fmt.Sprintf("cursor=%t", cursor), func(b *testing.B) {
							var after *int64
							if cursor {
								after = new(int64(covered))
							}
							b.ReportAllocs()
							b.ResetTimer()
							for range b.N {
								pending, err := store.PendingForGeneration(ctx, int64(1), after, 128)
								require.NoError(b, err)
								require.Len(b, pending, 128)
								require.Equal(b, int64(covered+1), pending[0].Doc)
							}
						})
					}
				})
			}
		})
	}
}

// BenchmarkQueryGenerationLarge compares the vec0 and scan paths on a large
// index. It is skipped unless KIT_BENCH_VECTORS names a vector count, since
// building the index takes minutes: KIT_BENCH_VECTORS=1200000 KIT_BENCH_DIMS=768,
// and KIT_BENCH_CHUNK sets the vec0 chunk size (default 64).
// KIT_BENCH_DB reuses an existing database file, built on first use.
func BenchmarkQueryGenerationLarge(b *testing.B) {
	count, _ := strconv.Atoi(os.Getenv("KIT_BENCH_VECTORS"))
	if count == 0 {
		b.Skip("set KIT_BENCH_VECTORS to run")
	}
	dims, _ := strconv.Atoi(os.Getenv("KIT_BENCH_DIMS"))
	if dims == 0 {
		dims = 768
	}
	chunk, _ := strconv.Atoi(os.Getenv("KIT_BENCH_CHUNK"))
	if chunk == 0 {
		// vec0 rewrites a whole chunk per insert, so the 1024 default makes
		// building a large index take days.
		chunk = 64
	}
	ctx := b.Context()
	path := os.Getenv("KIT_BENCH_DB")
	if path == "" {
		path = filepath.Join(b.TempDir(), "large.db")
	}
	_, statErr := os.Stat(path)
	driver := sqliteDriverBenches[1]
	driver.setup()
	db, err := sql.Open(driver.driverName, path)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, db.Close()) })
	db.SetMaxOpenConns(1) // one connection keeps the build's pragmas and avoids lock waits
	for _, pragma := range []string{"synchronous=OFF", "journal_mode=OFF", "locking_mode=EXCLUSIVE"} {
		_, err = db.ExecContext(ctx, "PRAGMA "+pragma)
		require.NoError(b, err)
	}
	_, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS messages (id INTEGER PRIMARY KEY, body TEXT, embed_gen INTEGER)`)
	require.NoError(b, err)
	store, err := sqlitevec.New[int64, int64](ctx, db, sqlitevec.Schema{
		DocsTable: "messages", IDColumn: "id", ContentColumn: "body", EmbedGenColumn: "embed_gen", VectorsPrefix: "message_vectors", VectorChunkSize: chunk,
	})
	require.NoError(b, err)
	require.NoError(b, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "bench", Dimensions: dims}, sqlitevec.StateActive))
	if statErr != nil {
		rng := rand.New(rand.NewPCG(1, 2))
		for start := 1; start <= count; start += 500 {
			var docs []sqlitevec.Document[int64]
			for id := start; id < min(start+500, count+1); id++ {
				_, err := db.ExecContext(ctx, `INSERT INTO messages (id, body) VALUES (?, 'x')`, id)
				require.NoError(b, err)
				v := make(vector.Vector, dims)
				for i := range v {
					v[i] = float32(rng.IntN(64)-32) / 8
				}
				docs = append(docs, sqlitevec.Document[int64]{Doc: int64(id), Vectors: []vector.ChunkVector{{Vector: v}}})
			}
			require.NoError(b, store.SaveDocuments(ctx, 1, docs))
		}
	}
	_, err = db.ExecContext(ctx, "PRAGMA locking_mode=NORMAL")
	require.NoError(b, err)
	_, err = db.ExecContext(ctx, "SELECT count(*) FROM messages") // releases the exclusive lock
	require.NoError(b, err)
	db.SetMaxOpenConns(0)
	query := make(vector.Vector, dims)
	for i := range query {
		query[i] = float32(i%7) - 3
	}
	for _, path := range []struct {
		name string
		mode int32
	}{{"vec0", sqlitevec.ScanVec0}, {"scan", sqlitevec.ScanForce}} {
		for _, limit := range []int{200, 4095} {
			b.Run(fmt.Sprintf("%s/k=%d", path.name, limit), func(b *testing.B) {
				sqlitevec.ForceScanPathForTest(b, path.mode)
				b.ReportAllocs()
				for range b.N {
					_, err := store.QueryGenerationWindow(ctx, 1, query, limit)
					require.NoError(b, err)
				}
			})
		}
	}
}
