package pgvector_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/pgvector"
)

var (
	cancelChunkScan      context.CancelFunc
	errCanceledChunkScan = errors.New("canceled during scan")
)

type cancelingChunkKey string

func (k *cancelingChunkKey) Scan(value any) error {
	switch value := value.(type) {
	case string:
		*k = cancelingChunkKey(value)
	case []byte:
		*k = cancelingChunkKey(value)
	default:
		return fmt.Errorf("unexpected key type %T", value)
	}
	if cancelChunkScan != nil {
		cancelChunkScan()
		return errCanceledChunkScan
	}
	return nil
}

func TestChunks(t *testing.T) {
	setupChunks := func(t *testing.T) (*sql.DB, *pgvector.Chunks[string]) {
		t.Helper()
		db := setupDB(t)
		ctx := t.Context()
		_, err := db.ExecContext(ctx, `CREATE TABLE "Mixed chunks" (doc_key text, chunk_index integer, embedding public.halfvec(2), PRIMARY KEY(doc_key,chunk_index))`)
		require.NoError(t, err)
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		require.NoError(t, err)
		chunks, err := pgvector.AttachChunks[string](ctx, tx, "Mixed chunks")
		require.NoError(t, err)
		require.NoError(t, tx.Commit())
		return db, chunks
	}
	sequence := func(key string, n int) iter.Seq2[pgvector.Chunk[string], error] {
		return func(yield func(pgvector.Chunk[string], error) bool) {
			for i := range n {
				if !yield(pgvector.Chunk[string]{Doc: key, ChunkIndex: i, Vector: vector.Vector{2, 1}}, nil) {
					return
				}
			}
		}
	}

	t.Run("nil transaction", func(t *testing.T) {
		_, chunks := setupChunks(t)
		consumed := false
		assert.NotPanics(t, func() {
			_, err := chunks.ReplaceTx(t.Context(), nil, []string{"key"}, func(func(pgvector.Chunk[string], error) bool) { consumed = true })
			assert.ErrorContains(t, err, "transaction")
		})
		assert.False(t, consumed)
		assert.NotPanics(t, func() {
			_, err := chunks.SearchTx(t.Context(), nil, vector.Vector{1, 0}, 1)
			assert.ErrorContains(t, err, "transaction")
		})
	})

	t.Run("stale repeatable read snapshot", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			nilStream bool
		}{{name: "replacement"}, {name: "clear", nilStream: true}} {
			t.Run(tc.name, func(t *testing.T) {
				db, chunks := setupChunks(t)
				ctx := t.Context()
				tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
				require.NoError(t, err)
				defer func() { _ = tx.Rollback() }()
				var count int
				require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM "Mixed chunks"`).Scan(&count))
				require.Zero(t, count)
				other, err := db.BeginTx(ctx, nil)
				require.NoError(t, err)
				defer func() { _ = other.Rollback() }()
				_, err = chunks.ReplaceTx(ctx, other, []string{"key"}, sequence("key", 1))
				require.NoError(t, err)
				require.NoError(t, other.Commit())

				consumed := false
				var replacements iter.Seq2[pgvector.Chunk[string], error]
				if !tc.nilStream {
					replacements = func(yield func(pgvector.Chunk[string], error) bool) {
						consumed = true
						yield(pgvector.Chunk[string]{Doc: "key", ChunkIndex: 1, Vector: vector.Vector{0, 1}}, nil)
					}
				}
				_, err = chunks.ReplaceTx(ctx, tx, []string{"key"}, replacements)
				require.ErrorContains(t, err, "requires READ COMMITTED")
				assert.False(t, consumed)
				require.NoError(t, tx.Rollback())
			})
		}
	})

	seed := func(t *testing.T, db *sql.DB, chunks *pgvector.Chunks[string], keys ...string) {
		t.Helper()
		ctx := t.Context()
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		n, err := chunks.ReplaceTx(ctx, tx, keys, func(yield func(pgvector.Chunk[string], error) bool) {
			for _, key := range keys {
				if !yield(pgvector.Chunk[string]{Doc: key, Vector: vector.Vector{2, 1}}, nil) {
					return
				}
			}
		})
		require.NoError(t, err)
		assert.Equal(t, len(keys), n)
		require.NoError(t, tx.Commit())
	}

	t.Run("replace batching", func(t *testing.T) {
		db, chunks := setupChunks(t)
		ctx := t.Context()
		seed(t, db, chunks, "replace", "other")
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		n, err := chunks.ReplaceTx(ctx, tx, []string{"replace", "other"}, func(yield func(pgvector.Chunk[string], error) bool) {
			for chunk, err := range sequence("replace", 201) {
				if chunk.ChunkIndex%2 == 1 {
					chunk.Doc = "other"
				}
				if chunk.ChunkIndex == 199 || chunk.ChunkIndex == 200 {
					var flushed int
					require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM "Mixed chunks"`).Scan(&flushed))
					if chunk.ChunkIndex == 199 {
						assert.Zero(t, flushed)
					} else {
						assert.Equal(t, 200, flushed)
					}
				}
				if !yield(chunk, err) {
					return
				}
			}
		})
		require.NoError(t, err)
		assert.Equal(t, 201, n)
		require.NoError(t, tx.Commit())
		var count, documents int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*), count(DISTINCT doc_key) FROM "Mixed chunks"`).Scan(&count, &documents))
		assert.Equal(t, 201, count)
		assert.Equal(t, 2, documents)
	})

	t.Run("search", func(t *testing.T) {
		for _, tc := range []struct {
			name, rows string
			query      vector.Vector
			limit      int
			docs       []string
			positions  []int
			scores     []float64
		}{
			{name: "score order", rows: `('covered', 0, '[2,1.001]'), ('other', 0, '[2,1]')`, query: vector.Vector{1, 0}, limit: 60, docs: []string{"other", "covered"}, scores: []float64{0.8944272, 0.8942525}},
			{name: "ties", rows: `('b', 2, '[1,0]'), ('b', 0, '[1,0]'), ('a', 1, '[1,0]'), ('a', 0, '[1,0]')`, query: vector.Vector{1, 0}, limit: 10, docs: []string{"a", "a", "b", "b"}, positions: []int{0, 1, 0, 2}},
			{name: "halfvec ranking", rows: `('a', 0, '[0.08,0.9968]'), ('b', 0, '[0,1]')`, query: vector.Vector{1e-8, 1e-7}, limit: 2, docs: []string{"b", "a"}},
			{name: "unusable rows", rows: `('null', 0, NULL), ('zero', 0, '[0,0]'), ('valid', 2, '[1,1]'), ('valid2', 3, '[0,1]')`, query: vector.Vector{1, 0}, limit: 10, docs: []string{"valid", "valid2"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db, chunks := setupChunks(t)
				ctx := t.Context()
				_, err := db.ExecContext(ctx, `INSERT INTO "Mixed chunks" VALUES `+tc.rows)
				require.NoError(t, err)
				tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
				require.NoError(t, err)
				defer func() { _ = tx.Rollback() }()
				page, err := chunks.SearchTx(ctx, tx, tc.query, tc.limit)
				require.NoError(t, err)
				require.Len(t, page.Hits, len(tc.docs))
				for i, hit := range page.Hits {
					assert.Equal(t, tc.docs[i], hit.Doc)
					if tc.positions != nil {
						assert.Equal(t, tc.positions[i], hit.ChunkIndex)
					}
					if tc.scores != nil {
						assert.InDelta(t, tc.scores[i], hit.Score, 1e-6)
					}
				}
				if tc.name == "score order" {
					assert.Equal(t, 60, page.ScanCap)
					page, err = chunks.SearchTx(ctx, tx, tc.query, -1)
					require.NoError(t, err)
					assert.Empty(t, page.Hits)
					assert.Zero(t, page.ScanCap)
				}
			})
		}
	})

	t.Run("reject vectors rounded to zero", func(t *testing.T) {
		db, chunks := setupChunks(t)
		ctx := t.Context()
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = chunks.ReplaceTx(ctx, tx, []string{"valid"}, func(yield func(pgvector.Chunk[string], error) bool) {
			yield(pgvector.Chunk[string]{Doc: "valid", ChunkIndex: 7, Vector: vector.Vector{1e-9, 0}}, nil)
		})
		require.ErrorContains(t, err, "zero norm")
		require.ErrorContains(t, err, "document valid chunk 7")
		_, err = chunks.SearchTx(ctx, tx, vector.Vector{1e-9, 0}, 10)
		require.ErrorContains(t, err, "zero norm")
		require.NoError(t, tx.Rollback())
	})

	t.Run("search dimension error", func(t *testing.T) {
		db, chunks := setupChunks(t)
		ctx := t.Context()
		seed(t, db, chunks, "selected")
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = chunks.SearchTx(ctx, tx, vector.Vector{1, 0, 0}, 1200)
		require.ErrorContains(t, err, "different halfvec dimensions")
		assert.NotContains(t, err.Error(), "restore hnsw")
	})

	t.Run("large limit search", func(t *testing.T) {
		db := setupDB(t)
		ctx := t.Context()
		_, err := db.ExecContext(ctx, `CREATE TABLE chunks (doc_key text NOT NULL, chunk_index integer NOT NULL, embedding public.halfvec(3))`)
		require.NoError(t, err)
		// Rare benchtest exception: pgvector caps hnsw.ef_search at 1000, so
		// crossing it with iterative_scan requires >1200 indexed rows. Do not
		// cargo-cult large generate_series fixtures into ordinary tests.
		_, err = db.ExecContext(ctx, `INSERT INTO chunks SELECT i::text, 0, format('[%s,%s,%s]', sin(i*0.91), cos(i*1.17), sin(i*0.23))::public.halfvec FROM generate_series(1,1600) i`) //nolint:kennlint // benchtest: pgvector ef_search ceiling exception
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `CREATE INDEX chunks_hnsw_idx ON chunks USING hnsw (embedding public.halfvec_cosine_ops)`)
		require.NoError(t, err)
		chunks, err := pgvector.AttachChunks[string](ctx, db, "chunks")
		require.NoError(t, err)
		// Search on a fresh connection where pgvector has not yet been loaded.
		db.SetMaxIdleConns(0)
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, `SET LOCAL enable_seqscan=off`)
		require.NoError(t, err)
		page, err := chunks.SearchTx(ctx, tx, vector.Vector{1, 0.3, 0.1}, 1200)
		require.NoError(t, err)
		require.Len(t, page.Hits, 1200)
		for i := 1; i < len(page.Hits); i++ {
			assert.GreaterOrEqual(t, page.Hits[i-1].Score, page.Hits[i].Score)
		}
		_, err = tx.ExecContext(ctx, `SELECT pg_stat_force_next_flush()`)
		require.NoError(t, err)
		require.NoError(t, tx.Commit())
		var scans int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT pg_stat_get_numscans('chunks_hnsw_idx'::regclass)`).Scan(&scans))
		assert.Positive(t, scans)
	})

	t.Run("small limit after indexed replacements", func(t *testing.T) {
		db := setupDB(t)
		ctx := t.Context()
		_, err := db.ExecContext(ctx, `CREATE TABLE chunks (doc_key text NOT NULL, chunk_index integer NOT NULL, embedding public.halfvec(2)) WITH (autovacuum_enabled=false); INSERT INTO chunks SELECT i::text, 0, format('[1,%s]', i / 1000.0)::public.halfvec FROM generate_series(1,400) i; CREATE INDEX chunks_hnsw_idx ON chunks USING hnsw (embedding public.halfvec_cosine_ops)`)
		require.NoError(t, err)
		chunks, err := pgvector.AttachChunks[string](ctx, db, "chunks")
		require.NoError(t, err)
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, `SET LOCAL enable_seqscan=off`)
		require.NoError(t, err)
		keys := make([]string, 200)
		for i := range keys {
			keys[i] = strconv.Itoa(i + 1)
		}
		_, err = chunks.ReplaceTx(ctx, tx, keys, func(yield func(pgvector.Chunk[string], error) bool) {
			for _, key := range keys {
				if !yield(pgvector.Chunk[string]{Doc: key, Vector: vector.Vector{0, 1}}, nil) {
					return
				}
			}
		})
		require.NoError(t, err)
		page, err := chunks.SearchTx(ctx, tx, vector.Vector{1, 0}, 10)
		require.NoError(t, err)
		require.Len(t, page.Hits, 10)
		_, err = tx.ExecContext(ctx, `SELECT pg_stat_force_next_flush()`)
		require.NoError(t, err)
		require.NoError(t, tx.Commit())
		var scans int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT pg_stat_get_numscans('chunks_hnsw_idx'::regclass)`).Scan(&scans))
		assert.Positive(t, scans)
	})

	t.Run("replace reports stream errors", func(t *testing.T) {
		db, chunks := setupChunks(t)
		ctx := t.Context()
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		wantErr := errors.New("stream failed")
		_, err = chunks.ReplaceTx(ctx, tx, []string{"replace"}, func(yield func(pgvector.Chunk[string], error) bool) {
			if !yield(pgvector.Chunk[string]{Doc: "replace", Vector: vector.Vector{2, 1}}, nil) {
				return
			}
			yield(pgvector.Chunk[string]{}, wantErr)
		})
		require.ErrorIs(t, err, wantErr)
		require.NoError(t, tx.Rollback())
	})
	t.Run("clear selected keys", func(t *testing.T) {
		db, chunks := setupChunks(t)
		ctx := t.Context()
		seed(t, db, chunks, "selected", "other")
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		n, err := chunks.ReplaceTx(ctx, tx, []string{"selected"}, nil)
		require.NoError(t, err)
		assert.Zero(t, n)
		require.NoError(t, tx.Commit())
		var count int
		var remaining string
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*), min(doc_key) FROM "Mixed chunks"`).Scan(&count, &remaining))
		assert.Equal(t, 1, count)
		assert.Equal(t, "other", remaining)
	})

	t.Run("attachment requires the extension's halfvec", func(t *testing.T) {
		db := setupDB(t)
		ctx := t.Context()
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		// Retain the real type's name and typmod, changing only its membership.
		_, err = tx.ExecContext(ctx, `ALTER EXTENSION vector DROP TYPE public.halfvec; CREATE TABLE fake_chunks (doc_key text NOT NULL, chunk_index int NOT NULL, embedding public.halfvec(2))`)
		require.NoError(t, err)
		_, err = pgvector.AttachChunks[string](ctx, tx, "fake_chunks")
		require.ErrorContains(t, err, "fixed-dimension halfvec")
	})

	t.Run("attachment requires supported columns", func(t *testing.T) {
		for _, tc := range []struct {
			name, columns string
			valid         bool
		}{
			{name: "text integer", columns: `doc_key text NOT NULL, chunk_index integer NOT NULL, embedding public.halfvec(2)`, valid: true},
			{name: "bigint bigint", columns: `doc_key bigint NOT NULL, chunk_index bigint NOT NULL, embedding public.halfvec(2)`, valid: true},
			{name: "missing position", columns: `doc_key text NOT NULL, embedding public.halfvec(2)`},
			{name: "missing key", columns: `chunk_index integer NOT NULL, embedding public.halfvec(2)`},
			{name: "uuid key", columns: `doc_key uuid NOT NULL, chunk_index integer NOT NULL, embedding public.halfvec(2)`},
			{name: "varchar key", columns: `doc_key varchar(8) NOT NULL, chunk_index integer NOT NULL, embedding public.halfvec(2)`},
			{name: "domain key", columns: `doc_key docid NOT NULL, chunk_index integer NOT NULL, embedding public.halfvec(2)`},
			{name: "nullable key", columns: `doc_key text, chunk_index integer NOT NULL, embedding public.halfvec(2)`},
			{name: "nullable position", columns: `doc_key text NOT NULL, chunk_index integer, embedding public.halfvec(2)`},
			{name: "text position", columns: `doc_key text NOT NULL, chunk_index text NOT NULL, embedding public.halfvec(2)`},
			{name: "smallint position", columns: `doc_key text NOT NULL, chunk_index smallint NOT NULL, embedding public.halfvec(2)`},
			{name: "domain position", columns: `doc_key text NOT NULL, chunk_index position_type NOT NULL, embedding public.halfvec(2)`},
			{name: "variable dimensions", columns: `doc_key text NOT NULL, chunk_index integer NOT NULL, embedding public.halfvec`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db := setupDB(t)
				ctx := t.Context()
				_, err := db.ExecContext(ctx, `CREATE DOMAIN docid AS text; CREATE DOMAIN position_type AS integer; CREATE TABLE chunks (`+tc.columns+`)`)
				require.NoError(t, err)
				_, err = pgvector.AttachChunks[any](ctx, db, "chunks")
				if tc.valid {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, "requires non-null text or bigint doc_key")
				}
			})
		}
	})

	t.Run("null selected key", func(t *testing.T) {
		db := setupDB(t)
		ctx := t.Context()
		_, err := db.ExecContext(ctx, `CREATE TABLE chunks (doc_key text NOT NULL, chunk_index int NOT NULL, embedding public.halfvec(2))`)
		require.NoError(t, err)
		chunks, err := pgvector.AttachChunks[sql.NullString](ctx, db, "chunks")
		require.NoError(t, err)
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = chunks.ReplaceTx(ctx, tx, []sql.NullString{{Valid: false}}, nil)
		require.ErrorContains(t, err, "selected document key is null")
	})

	t.Run("search path", func(t *testing.T) {
		t.Run("attachment follows resolved table", func(t *testing.T) {
			db, chunks := setupChunks(t)
			ctx := t.Context()
			seed(t, db, chunks, "original")
			tx, err := db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			_, err = tx.ExecContext(ctx, `CREATE TEMP TABLE "Mixed chunks" (doc_key text NOT NULL, chunk_index int NOT NULL, embedding public.halfvec(2)); INSERT INTO "Mixed chunks" VALUES ('shadow',0,'[1,0]'); SET LOCAL search_path=pg_temp`)
			require.NoError(t, err)
			page, err := chunks.SearchTx(ctx, tx, vector.Vector{1, 0}, 10)
			require.NoError(t, err)
			require.Len(t, page.Hits, 1)
			assert.Equal(t, "original", page.Hits[0].Doc)
			_, err = chunks.ReplaceTx(ctx, tx, []string{"original"}, sequence("original", 1))
			require.NoError(t, err)
			var shadowCount int
			require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM "Mixed chunks"`).Scan(&shadowCount))
			assert.Equal(t, 1, shadowCount)
		})
	})

	t.Run("bigint keys round trip", func(t *testing.T) {
		db := setupDB(t)
		ctx := t.Context()
		_, err := db.ExecContext(ctx, `CREATE TABLE bigint_chunks (doc_key bigint NOT NULL, chunk_index bigint NOT NULL, embedding public.halfvec(2))`)
		require.NoError(t, err)
		chunks, err := pgvector.AttachChunks[int64](ctx, db, "bigint_chunks")
		require.NoError(t, err)
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		n, err := chunks.ReplaceTx(ctx, tx, []int64{12}, func(yield func(pgvector.Chunk[int64], error) bool) {
			yield(pgvector.Chunk[int64]{Doc: 12, ChunkIndex: 7, Vector: vector.Vector{1, 0}}, nil)
		})
		require.NoError(t, err)
		assert.Equal(t, 1, n)
		page, err := chunks.SearchTx(ctx, tx, vector.Vector{1, 0}, 1)
		require.NoError(t, err)
		require.Len(t, page.Hits, 1)
		assert.Equal(t, int64(12), page.Hits[0].Doc)
		assert.Equal(t, 7, page.Hits[0].ChunkIndex)
	})

	t.Run("selected keys are stable during streaming", func(t *testing.T) {
		db := setupDB(t)
		ctx := t.Context()
		_, err := db.ExecContext(ctx, `CREATE TABLE binary_keys (doc_key text NOT NULL, chunk_index bigint NOT NULL, embedding public.halfvec(2))`)
		require.NoError(t, err)
		chunks, err := pgvector.AttachChunks[any](ctx, db, "binary_keys")
		require.NoError(t, err)
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		key := []byte("a")
		_, err = chunks.ReplaceTx(ctx, tx, []any{key}, func(yield func(pgvector.Chunk[any], error) bool) {
			key[0] = 'b'
			yield(pgvector.Chunk[any]{Doc: []byte("b"), Vector: vector.Vector{1, 0}}, nil)
		})
		require.ErrorContains(t, err, "outside the selected keys")
		require.NoError(t, tx.Rollback())

		tx, err = db.BeginTx(ctx, nil)
		require.NoError(t, err)
		key = []byte("a")
		_, err = chunks.ReplaceTx(ctx, tx, []any{[]byte("a"), []byte("b")}, func(yield func(pgvector.Chunk[any], error) bool) {
			if !yield(pgvector.Chunk[any]{Doc: key, ChunkIndex: 0, Vector: vector.Vector{1, 0}}, nil) {
				return
			}
			key[0] = 'b'
			yield(pgvector.Chunk[any]{Doc: key, ChunkIndex: 1, Vector: vector.Vector{1, 0}}, nil)
		})
		require.NoError(t, err)
		var keys string
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT string_agg(doc_key, '' ORDER BY chunk_index) FROM binary_keys`).Scan(&keys))
		assert.Equal(t, "ab", keys)
		require.NoError(t, tx.Rollback())
	})

	t.Run("search restores settings", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			cancel bool
		}{
			{name: "success"},
			{name: "canceled scan", cancel: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db := setupDB(t)
				ctx := t.Context()
				_, err := db.ExecContext(ctx, `CREATE TABLE chunks (doc_key text NOT NULL, chunk_index int NOT NULL, embedding public.halfvec(2)); INSERT INTO chunks VALUES ('key', 0, '[1,0]')`)
				require.NoError(t, err)
				chunks, err := pgvector.AttachChunks[cancelingChunkKey](ctx, db, "chunks")
				require.NoError(t, err)
				tx, err := db.BeginTx(ctx, nil)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback() }()
				_, err = tx.ExecContext(ctx, `SET LOCAL hnsw.ef_search=77; SET LOCAL hnsw.iterative_scan='strict_order'`)
				require.NoError(t, err)
				searchCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				if tc.cancel {
					cancelChunkScan = cancel
					defer func() { cancelChunkScan = nil }()
				}
				_, err = chunks.SearchTx(searchCtx, tx, vector.Vector{1, 0}, 1200)
				if tc.cancel {
					require.ErrorIs(t, err, errCanceledChunkScan)
				} else {
					require.NoError(t, err)
				}
				var ef, iterative string
				require.NoError(t, tx.QueryRowContext(ctx, `SELECT current_setting('hnsw.ef_search'), current_setting('hnsw.iterative_scan')`).Scan(&ef, &iterative))
				assert.Equal(t, "77", ef)
				assert.Equal(t, "strict_order", iterative)
			})
		}
	})

	t.Run("scan cap respects hnsw.max_scan_tuples", func(t *testing.T) {
		db := setupDB(t)
		ctx := t.Context()
		_, err := db.ExecContext(ctx, `CREATE TABLE chunks (doc_key text NOT NULL, chunk_index integer NOT NULL, embedding public.halfvec(3))`)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `INSERT INTO chunks SELECT i::text, 0, format('[%s,%s,%s]', sin(i*0.91), cos(i*1.17), sin(i*0.23))::public.halfvec FROM generate_series(1,120) i`)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `CREATE INDEX chunks_hnsw_idx ON chunks USING hnsw (embedding public.halfvec_cosine_ops)`)
		require.NoError(t, err)
		chunks, err := pgvector.AttachChunks[string](ctx, db, "chunks")
		require.NoError(t, err)
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, `SET LOCAL enable_seqscan=off; SELECT '[1,0,0]'::public.halfvec; SET LOCAL hnsw.max_scan_tuples=20`)
		require.NoError(t, err)
		page, err := chunks.SearchTx(ctx, tx, vector.Vector{1, 0.3, 0.1}, 100)
		require.NoError(t, err)
		assert.Equal(t, 20, page.ScanCap)
		assert.Len(t, page.Hits, page.ScanCap)
	})

	t.Run("query exec modes", func(t *testing.T) {
		type namedText string
		type namedInt int64
		for _, mode := range []string{"cache_statement", "cache_describe", "describe_exec", "exec", "simple_protocol"} {
			t.Run(mode, func(t *testing.T) {
				db := setupDBWithQueryMode(t, mode)
				ctx := t.Context()
				_, err := db.ExecContext(ctx, `CREATE TABLE text_chunks (doc_key text NOT NULL, chunk_index integer NOT NULL, embedding public.halfvec(2), PRIMARY KEY(doc_key, chunk_index))`)
				require.NoError(t, err)
				_, err = db.ExecContext(ctx, `CREATE TABLE int_chunks (doc_key bigint NOT NULL, chunk_index bigint NOT NULL, embedding public.halfvec(2), PRIMARY KEY(doc_key, chunk_index))`)
				require.NoError(t, err)

				// Named string keys, special characters, clear, and empty key list.
				textChunks, err := pgvector.AttachChunks[namedText](ctx, db, "text_chunks")
				require.NoError(t, err)
				tx, err := db.BeginTx(ctx, nil)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback() }()
				n, err := textChunks.ReplaceTx(ctx, tx, []namedText{"a", "", "NULL", `{x,"y"}`}, func(yield func(pgvector.Chunk[namedText], error) bool) {
					for _, k := range []namedText{"a", "", "NULL", `{x,"y"}`} {
						if !yield(pgvector.Chunk[namedText]{Doc: k, Vector: vector.Vector{1, 0}}, nil) {
							return
						}
					}
				})
				require.NoError(t, err)
				assert.Equal(t, 4, n)
				n, err = textChunks.ReplaceTx(ctx, tx, []namedText{"a", "NULL"}, nil)
				require.NoError(t, err)
				assert.Zero(t, n)
				n, err = textChunks.ReplaceTx(ctx, tx, []namedText{}, nil)
				require.NoError(t, err)
				assert.Zero(t, n)
				page, err := textChunks.SearchTx(ctx, tx, vector.Vector{1, 0}, 10)
				require.NoError(t, err)
				require.Len(t, page.Hits, 2)
				assert.Equal(t, []namedText{"", `{x,"y"}`}, []namedText{page.Hits[0].Doc, page.Hits[1].Doc})

				// []byte keys on a text table must round-trip as text, not bytea hex.
				byteChunks, err := pgvector.AttachChunks[any](ctx, db, "text_chunks")
				require.NoError(t, err)
				n, err = byteChunks.ReplaceTx(ctx, tx, []any{[]byte("b1"), "b2"}, func(yield func(pgvector.Chunk[any], error) bool) {
					if !yield(pgvector.Chunk[any]{Doc: []byte("b1"), ChunkIndex: 0, Vector: vector.Vector{0, 1}}, nil) {
						return
					}
					yield(pgvector.Chunk[any]{Doc: "b2", ChunkIndex: 0, Vector: vector.Vector{0, 1}}, nil)
				})
				require.NoError(t, err)
				assert.Equal(t, 2, n)
				var stored string
				require.NoError(t, tx.QueryRowContext(ctx, `SELECT string_agg(doc_key, ',' ORDER BY doc_key) FROM text_chunks WHERE doc_key IN ('b1', 'b2')`).Scan(&stored))
				assert.Equal(t, "b1,b2", stored)
				_, err = byteChunks.ReplaceTx(ctx, tx, []any{[]byte("b1")}, nil)
				require.NoError(t, err)
				require.NoError(t, tx.QueryRowContext(ctx, `SELECT string_agg(doc_key, ',' ORDER BY doc_key) FROM text_chunks WHERE doc_key IN ('b1', 'b2')`).Scan(&stored))
				assert.Equal(t, "b2", stored)
				_, err = byteChunks.ReplaceTx(ctx, tx, []any{[]byte(nil)}, nil)
				require.ErrorContains(t, err, "selected document key is null")

				// Named integer keys, clear, and empty key list on a bigint table.
				intChunks, err := pgvector.AttachChunks[namedInt](ctx, db, "int_chunks")
				require.NoError(t, err)
				n, err = intChunks.ReplaceTx(ctx, tx, []namedInt{10, 20}, func(yield func(pgvector.Chunk[namedInt], error) bool) {
					if !yield(pgvector.Chunk[namedInt]{Doc: 10, ChunkIndex: 1, Vector: vector.Vector{1, 0}}, nil) {
						return
					}
					yield(pgvector.Chunk[namedInt]{Doc: 20, ChunkIndex: 2, Vector: vector.Vector{0, 1}}, nil)
				})
				require.NoError(t, err)
				assert.Equal(t, 2, n)
				n, err = intChunks.ReplaceTx(ctx, tx, []namedInt{10}, nil)
				require.NoError(t, err)
				assert.Zero(t, n)
				n, err = intChunks.ReplaceTx(ctx, tx, nil, nil)
				require.NoError(t, err)
				assert.Zero(t, n)
				intPage, err := intChunks.SearchTx(ctx, tx, vector.Vector{0, 1}, 10)
				require.NoError(t, err)
				require.Len(t, intPage.Hits, 1)
				assert.Equal(t, namedInt(20), intPage.Hits[0].Doc)
				assert.Equal(t, 2, intPage.Hits[0].ChunkIndex)
			})
		}
	})
}
