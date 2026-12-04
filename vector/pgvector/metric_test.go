package pgvector_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/search/sqlquery"
	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/pgvector"
)

// metricCorpus orders differently under every metric for the query
// (1, 0, 0); documents 1 and 3 tie on cosine.
var metricCorpus = map[int64]vector.Vector{
	1: {10, 0, 0},
	2: {1, 0.1, 0},
	3: {0.5, 0, 0},
	4: {0, 1, 0},
}

func expectedMetricScore(metric vector.Metric, v vector.Vector) float64 {
	var dot, vv, l2 float64
	for i, b := range v {
		a := 0.0
		if i == 0 {
			a = 1
		}
		dot += a * float64(b)
		vv += float64(b) * float64(b)
		l2 += (a - float64(b)) * (a - float64(b))
	}
	switch metric {
	case vector.MetricL2:
		return -math.Sqrt(l2)
	case vector.MetricInnerProduct:
		return dot
	default:
		return dot / math.Sqrt(vv)
	}
}

func TestGenerationMetricsRankAndScore(t *testing.T) {
	for _, shared := range []bool{false, true} {
		for _, tc := range []struct {
			metric vector.Metric
			order  []int64
		}{
			{vector.MetricCosine, []int64{1, 3, 2, 4}},
			{vector.MetricL2, []int64{2, 3, 4, 1}},
			{vector.MetricInnerProduct, []int64{1, 2, 3, 4}},
		} {
			name := string(tc.metric)
			if shared {
				name += "/shared"
			}
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				db := setupDB(t)
				_, err := db.ExecContext(ctx, `CREATE TABLE docs (id BIGINT PRIMARY KEY, body TEXT, revision INTEGER);
INSERT INTO docs VALUES (1,'a',1),(2,'b',1),(3,'c',1),(4,'d',1)`)
				require.NoError(t, err)
				schema := pgvector.Schema{DocsTable: "docs", IDColumn: "id", ContentColumn: "body", RevisionColumn: "revision", Prefix: "vectors", SharedChunks: shared}
				require.NoError(t, pgvector.Install(ctx, db, schema))
				if shared {
					_, err = db.ExecContext(ctx, `CREATE TABLE vectors_chunks (generation_id BIGINT NOT NULL, doc_key BIGINT NOT NULL REFERENCES docs(id) ON DELETE CASCADE, chunk_index INTEGER NOT NULL, embedding public.halfvec NOT NULL, PRIMARY KEY (generation_id, doc_key, chunk_index))`)
					require.NoError(t, err)
				}
				store, err := pgvector.New[int64, string](ctx, db, schema)
				require.NoError(t, err)
				require.NoError(t, store.EnsureGeneration(ctx, "g", vector.Generation{Model: "m", Dimensions: 3, Metric: tc.metric}, vector.StateActive))
				for doc, v := range metricCorpus {
					require.NoError(t, store.SaveVectors(ctx, "g", doc, 1, []vector.ChunkVector{{Vector: v}}))
				}
				for _, predicate := range []sqlquery.Predicate{{}, {SQL: "d.id <> ?", Args: []any{99}}} {
					hits, err := store.QueryGenerationWithPredicate(ctx, "g", vector.Vector{1, 0, 0}, 4, predicate)
					require.NoError(t, err)
					docs := make([]int64, len(hits))
					for i, hit := range hits {
						docs[i] = hit.Doc
						assert.InDelta(t, expectedMetricScore(tc.metric, metricCorpus[hit.Doc]), hit.Score, 1e-2, "document %d", hit.Doc)
					}
					assert.Equal(t, tc.order, docs)
				}
			})
		}
	}
}

func TestGenerationMetricNeedsMetricColumn(t *testing.T) {
	ctx := t.Context()
	db := setupDB(t)
	_, err := db.ExecContext(ctx, `CREATE TABLE docs (id BIGINT PRIMARY KEY, body TEXT, revision INTEGER);
CREATE TABLE vectors_generations (id BIGSERIAL PRIMARY KEY, gen_key TEXT UNIQUE NOT NULL, fingerprint TEXT NOT NULL, dimension INTEGER NOT NULL, state TEXT NOT NULL);
CREATE TABLE vectors_stamps (generation_id BIGINT NOT NULL, doc_key BIGINT NOT NULL REFERENCES docs(id) ON DELETE CASCADE, revision INTEGER, PRIMARY KEY(generation_id, doc_key))`)
	require.NoError(t, err)
	schema := pgvector.Schema{DocsTable: "docs", IDColumn: "id", ContentColumn: "body", RevisionColumn: "revision", Prefix: "vectors"}
	store, err := pgvector.New[int64, string](ctx, db, schema)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, "cosine", vector.Generation{Model: "m", Dimensions: 3}, vector.StateActive))
	require.ErrorContains(t, store.EnsureGeneration(ctx, "l2", vector.Generation{Model: "m", Dimensions: 3, Metric: vector.MetricL2}, vector.StateActive), "metric column")

	// A store opened before Install added the column sees it afterward.
	require.NoError(t, pgvector.Install(ctx, db, schema))
	require.NoError(t, store.EnsureGeneration(ctx, "l2", vector.Generation{Model: "m", Dimensions: 3, Metric: vector.MetricL2}, vector.StateActive))
	require.Error(t, store.EnsureGeneration(ctx, "l2", vector.Generation{Model: "m", Dimensions: 3}, vector.StateActive), "metric is part of the model")

	_, err = db.ExecContext(ctx, `INSERT INTO docs (id, body, revision) VALUES (1, 'huge', 1)`)
	require.NoError(t, err)
	err = store.SaveVectors(ctx, "l2", 1, 1, []vector.ChunkVector{{Vector: vector.Vector{70000, 0, 0}}})
	require.ErrorIs(t, err, pgvector.ErrVectorRange)
}
