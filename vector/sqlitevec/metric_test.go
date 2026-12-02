package sqlitevec_test

import (
	"database/sql"
	"math"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/sqlitevec"
)

// metricCorpus has vectors whose order differs under every metric for the
// query (1, 0, 0): documents 1 and 3 tie on cosine, document 1 is far by
// L2 but largest by inner product.
var metricCorpus = map[int64]vector.Vector{
	1: {10, 0, 0},
	2: {1, 0.1, 0},
	3: {0.5, 0, 0},
	4: {0, 1, 0},
}

var metricQuery = vector.Vector{1, 0, 0}

func expectedMetricScore(metric vector.Metric, v vector.Vector) float64 {
	var dot, vv, qq, l2 float64
	for i := range v {
		a, b := float64(metricQuery[i]), float64(v[i])
		dot += a * b
		vv += b * b
		qq += a * a
		l2 += (a - b) * (a - b)
	}
	switch metric {
	case vector.MetricL2:
		return -math.Sqrt(l2)
	case vector.MetricInnerProduct:
		return dot
	default:
		return dot / math.Sqrt(vv*qq)
	}
}

func setupMetricStore(t *testing.T, metric vector.Metric) (*sql.DB, *sqlitevec.Store[int64, int64]) {
	t.Helper()
	db, store := setup(t)
	ctx := t.Context()
	_, err := db.ExecContext(ctx, `INSERT INTO messages (id, body) VALUES (1, 'a'), (2, 'b'), (3, 'c'), (4, 'd')`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3, Metric: metric}, sqlitevec.StateActive))
	for doc, v := range metricCorpus {
		require.NoError(t, store.SaveVectors(ctx, 1, doc, nil, []vector.ChunkVector{{ChunkIndex: 0, Vector: v}}))
	}
	return db, store
}

func TestGenerationMetricsRankAndScore(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		metric vector.Metric
		order  []int64
	}{
		{vector.MetricCosine, []int64{1, 3, 2, 4}},
		{vector.MetricL2, []int64{2, 3, 4, 1}},
		{vector.MetricInnerProduct, []int64{1, 2, 3, 4}},
	} {
		t.Run(string(tc.metric), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db, store := setupMetricStore(t, tc.metric)
			checkHits := func(t *testing.T, hits []vector.Hit[int64]) {
				t.Helper()
				docs := make([]int64, len(hits))
				for i, hit := range hits {
					docs[i] = hit.Doc
					assert.InDelta(t, expectedMetricScore(tc.metric, metricCorpus[hit.Doc]), hit.Score, 1e-4, "document %d", hit.Doc)
				}
				assert.Equal(t, tc.order, docs)
			}

			hits, err := store.QueryGeneration(ctx, 1, metricQuery, 4)
			require.NoError(t, err)
			slicesStableByScore(hits)
			checkHits(t, hits)

			window, err := store.QueryGenerationWindow(ctx, 1, metricQuery, 3)
			require.NoError(t, err)
			require.True(t, window.HasProbe)
			slicesStableByScore(window.Hits)
			checkHits(t, append(window.Hits, vector.Hit[int64]{Doc: tc.order[3], Score: window.ProbeScore}))

			q, err := store.BuildFilteredQuery(ctx, db, 1, metricQuery, sqlitevec.FilteredQuery{ResultLimit: 4})
			require.NoError(t, err)
			filtered, err := q.All(ctx, db, func(rows *sql.Rows) (vector.Hit[int64], error) {
				var hit vector.Hit[int64]
				var distance float64
				if err := rows.Scan(&hit.Doc, &hit.ChunkIndex, &hit.Revision, &distance); err != nil {
					return hit, err
				}
				score, err := tc.metric.ScoreFromDistance(distance)
				hit.Score = score
				return hit, err
			})
			require.NoError(t, err)
			checkHits(t, filtered)
		})
	}
}

// slicesStableByScore orders tied KNN hits by document, the order the
// filtered query guarantees, so one expectation covers every query.
func slicesStableByScore(hits []vector.Hit[int64]) {
	for i := 1; i < len(hits); i++ {
		for j := i; j > 0 && hits[j].Score == hits[j-1].Score && hits[j].Doc < hits[j-1].Doc; j-- {
			hits[j], hits[j-1] = hits[j-1], hits[j]
		}
	}
}

func TestGenerationMetricIsPartOfModelIdentity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, store := setup(t)
	model := vector.Generation{Model: "m", Dimensions: 3}
	require.NoError(t, store.EnsureGeneration(ctx, 1, model, sqlitevec.StateActive))
	model.Metric = vector.MetricCosine
	require.NoError(t, store.EnsureGeneration(ctx, 1, model, sqlitevec.StateActive), "explicit cosine is the default metric")
	model.Metric = vector.MetricL2
	require.Error(t, store.EnsureGeneration(ctx, 1, model, sqlitevec.StateActive))
	model.Metric = "manhattan"
	require.ErrorIs(t, store.EnsureGeneration(ctx, 2, model, sqlitevec.StateActive), vector.ErrUnsupportedMetric)

	gens, err := store.Generations(ctx)
	require.NoError(t, err)
	require.Len(t, gens, 1)
	assert.Equal(t, vector.MetricCosine, gens[0].Metric)
}

func TestNewAddsMetricColumnToExistingGenerations(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, err := openSQLiteTestDB(t, filepath.Join(t.TempDir(), "vec.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	_, err = db.ExecContext(ctx, `CREATE TABLE messages (id INTEGER PRIMARY KEY, body TEXT, embed_gen INTEGER);
CREATE TABLE message_vectors_generations (
    ordinal     INTEGER PRIMARY KEY,
    gen_key     UNIQUE,
    fingerprint TEXT NOT NULL,
    dimension   INTEGER NOT NULL,
    state       TEXT NOT NULL
);
CREATE VIRTUAL TABLE message_vectors_v1 USING vec0(embedding float[3] distance_metric=cosine);
INSERT INTO messages (id, body) VALUES (1, 'a'), (2, 'b');`)
	require.NoError(t, err)
	model := vector.Generation{Model: "m", Dimensions: 3}
	_, err = db.ExecContext(ctx, `INSERT INTO message_vectors_generations (ordinal, gen_key, fingerprint, dimension, state) VALUES (1, 1, ?, 3, 'active')`, model.Fingerprint())
	require.NoError(t, err)

	store, err := sqlitevec.New[int64, int64](ctx, db, sqlitevec.Schema{
		DocsTable: "messages", IDColumn: "id", ContentColumn: "body", EmbedGenColumn: "embed_gen", VectorsPrefix: "message_vectors",
	})
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, model, sqlitevec.StateActive))
	require.NoError(t, store.SaveVectors(ctx, 1, 1, nil, []vector.ChunkVector{{Vector: vector.Vector{1, 0, 0}}}))
	require.NoError(t, store.SaveVectors(ctx, 1, 2, nil, []vector.ChunkVector{{Vector: vector.Vector{0, 1, 0}}}))
	hits, err := store.QueryGeneration(ctx, 1, vector.Vector{1, 0, 0}, 1)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, int64(1), hits[0].Doc)
	assert.InDelta(t, 1, hits[0].Score, 1e-6)
}

func TestReadOnlyStoreReadsGenerationsWithoutMetricColumn(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "vec.db")
	db, err := openSQLiteTestDB(t, path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	_, err = db.ExecContext(ctx, `CREATE TABLE messages (id INTEGER PRIMARY KEY, body TEXT, embed_gen INTEGER);
INSERT INTO messages (id, body) VALUES (1, 'a'), (2, 'b');`)
	require.NoError(t, err)
	schema := sqlitevec.Schema{
		DocsTable: "messages", IDColumn: "id", ContentColumn: "body", EmbedGenColumn: "embed_gen", VectorsPrefix: "message_vectors",
	}
	legacy, err := sqlitevec.New[int64, int64](ctx, db, schema)
	require.NoError(t, err)
	require.NoError(t, legacy.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	// Catalogs written before generations recorded a metric lack the column.
	_, err = db.ExecContext(ctx, `ALTER TABLE message_vectors_generations DROP COLUMN metric`)
	require.NoError(t, err)

	uriPath := filepath.ToSlash(path)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	reader, err := openSQLiteTestDB(t, (&url.URL{Scheme: "file", Path: uriPath, RawQuery: "mode=ro"}).String())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reader.Close()) })
	readStore, err := sqlitevec.New[int64, int64](ctx, reader, schema)
	require.NoError(t, err, "a read-only handle opens a catalog that predates metrics")
	gens, err := readStore.Generations(ctx)
	require.NoError(t, err)
	require.Len(t, gens, 1)
	assert.Equal(t, vector.MetricCosine, gens[0].Metric)

	writeStore, err := sqlitevec.New[int64, int64](ctx, db, schema)
	require.NoError(t, err)
	require.NoError(t, writeStore.EnsureGeneration(ctx, 2, vector.Generation{Model: "m", Dimensions: 3, Metric: vector.MetricL2}, sqlitevec.StateActive))
	require.NoError(t, writeStore.SaveVectors(ctx, 2, 1, nil, []vector.ChunkVector{{Vector: vector.Vector{10, 0, 0}}}))
	require.NoError(t, writeStore.SaveVectors(ctx, 2, 2, nil, []vector.ChunkVector{{Vector: vector.Vector{0, 1, 0}}}))

	// The read-only store sees the column the writer added.
	active, ok, err := readStore.ActiveGeneration(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, int64(2), active.Key)
	assert.Equal(t, vector.MetricL2, active.Metric)
	hits, err := readStore.QueryGeneration(ctx, 2, vector.Vector{1, 0, 0}, 2)
	require.NoError(t, err)
	require.Len(t, hits, 2)
	assert.Equal(t, int64(2), hits[0].Doc, "L2 ranks the nearer vector first, unlike cosine")
	assert.InDelta(t, -math.Sqrt(2), hits[0].Score, 1e-6)
}
