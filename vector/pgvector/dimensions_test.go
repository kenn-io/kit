package pgvector_test

import (
	"math"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/search/sqlquery"
	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/pgvector"
)

func TestGenerationDimensionLimits(t *testing.T) {
	ctx := t.Context()
	db, store := setupActiveStore(t)
	for _, dim := range []int{0, 16001} {
		err := store.EnsureGeneration(ctx, "invalid", vector.Generation{Dimensions: dim}, vector.StateBuilding)
		require.ErrorContains(t, err, "invalid generation dimension")
	}
	for _, dim := range []int{4000, 4001, 16000} {
		gen := strconv.Itoa(dim)
		require.NoError(t, store.EnsureGeneration(ctx, gen, vector.Generation{Dimensions: dim}, vector.StateBuilding))
		var indexed bool
		require.NoError(t, db.QueryRowContext(ctx, `SELECT to_regclass('vectors_chunks_g' || id || '_hnsw') IS NOT NULL FROM vectors_generations WHERE gen_key=$1`, gen).Scan(&indexed))
		assert.Equal(t, dim == 4000, indexed, "HNSW at %d dimensions", dim)
		v := make(vector.Vector, dim)
		v[dim-1] = 1
		require.NoError(t, store.SaveVectors(ctx, gen, 1, 1, []vector.ChunkVector{{Vector: v}}))
		hits, err := store.QueryGeneration(ctx, gen, v, 1)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		assert.InDelta(t, 1, hits[0].Score, 1e-6)
	}
}

func TestWideGenerationExactSearch(t *testing.T) {
	for _, mode := range []string{"managed", "shared"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db, _ := setup(t)
			schema := pgvector.Schema{DocsTable: "docs", IDColumn: "id", ContentColumn: "body", RevisionColumn: "revision", Prefix: "vectors", SharedChunks: mode == "shared"}
			if schema.SharedChunks {
				_, err := db.ExecContext(ctx, `CREATE TABLE vectors_chunks (generation_id bigint NOT NULL, doc_key bigint NOT NULL REFERENCES docs(id) ON DELETE CASCADE, chunk_index integer NOT NULL, embedding public.halfvec NOT NULL, PRIMARY KEY(generation_id,doc_key,chunk_index))`)
				require.NoError(t, err)
			}
			_, err := db.ExecContext(ctx, `INSERT INTO docs VALUES (1,'a',1),(2,'b',1),(3,'c',1)`)
			require.NoError(t, err)
			store, err := pgvector.New[int64, string](ctx, db, schema)
			require.NoError(t, err)
			require.NoError(t, store.EnsureGeneration(ctx, "old", vector.Generation{Dimensions: 2}, vector.StateActive))
			require.NoError(t, store.SaveVectors(ctx, "old", 1, 1, []vector.ChunkVector{{Vector: vector.Vector{1, 0}}}))

			// Only the last component distinguishes the documents. Dropping the
			// tail on either writes or queries would make the cosine scores tie.
			wide := vector.Generation{Dimensions: 4096}
			vec := func(last float32) vector.Vector {
				v := make(vector.Vector, wide.Dimensions)
				v[0], v[len(v)-1] = 1, last
				return v
			}
			require.NoError(t, store.EnsureGeneration(ctx, "wide", wide, vector.StateBuilding))
			require.NoError(t, store.SaveVectors(ctx, "wide", 1, 1, []vector.ChunkVector{{Vector: vec(-1)}}))
			require.ErrorIs(t, store.Activate(ctx, "wide"), vector.ErrUncovered)
			tx, err := db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			stale, err := store.SaveDocuments(ctx, tx, "wide", []pgvector.Document[int64]{
				{Doc: 2, Revision: 1, Vectors: []vector.ChunkVector{{Vector: vec(0)}}},
				{Doc: 3, Revision: 1, Vectors: []vector.ChunkVector{{Vector: vec(1)}}},
			})
			require.NoError(t, err)
			assert.Empty(t, stale)
			require.NoError(t, tx.Commit())

			store, err = pgvector.New[int64, string](ctx, db, schema)
			require.NoError(t, err)
			require.NoError(t, store.EnsureGeneration(ctx, "wide", wide, vector.StateBuilding))
			old, err := store.QueryGeneration(ctx, "old", vector.Vector{1, 0}, 1)
			require.NoError(t, err)
			require.Len(t, old, 1)
			assert.Equal(t, int64(1), old[0].Doc)
			require.NoError(t, store.Activate(ctx, "wide"))
			live, err := store.LiveGenerations(ctx)
			require.NoError(t, err)
			assert.Equal(t, []string{"wide"}, live)
			hits, err := store.QueryGeneration(ctx, "wide", vec(1), 3)
			require.NoError(t, err)
			require.Len(t, hits, 3)
			for i, score := range []float64{1, 1 / math.Sqrt2, 0} {
				assert.Equal(t, int64(3-i), hits[i].Doc)
				assert.InDelta(t, score, hits[i].Score, 1e-6)
			}
			_, err = db.ExecContext(ctx, `UPDATE docs SET revision=2 WHERE id=2`)
			require.NoError(t, err)
			hits, err = store.QueryGenerationWithPredicate(ctx, "wide", vec(1), 1, sqlquery.Predicate{SQL: "d.id <> ?", Args: []any{3}})
			require.NoError(t, err)
			require.Len(t, hits, 1)
			assert.Equal(t, int64(1), hits[0].Doc)
		})
	}
}
