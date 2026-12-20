package sqlitevec_test

import (
	"database/sql"
	"math"
	"net/url"
	"path/filepath"
	"slices"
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
			db, store := setupMetricStore(t, tc.metric)
			for search, hits := range searchEveryWay(t, db, store, tc.metric, metricQuery, len(tc.order)) {
				docs := make([]int64, len(hits))
				for i, hit := range hits {
					docs[i] = hit.Doc
					assert.InDelta(t, expectedMetricScore(tc.metric, metricCorpus[hit.Doc]), hit.Score, 1e-4, "%s search, document %d", search, hit.Doc)
				}
				assert.Equal(t, tc.order, docs, "%s search", search)
			}
		})
	}
}

// TestInnerProductRanksVectorsWithLargePerpendicularComponents keeps inner
// products exact enough to rank vectors whose length lies mostly
// perpendicular to the query. Documents 1 and 2 are 10,000 long, yet their
// inner products with the query are only 3 and 2.
func TestInnerProductRanksVectorsWithLargePerpendicularComponents(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, store := setup(t)
	_, err := db.ExecContext(ctx, `INSERT INTO messages (id, body) VALUES (1, 'a'), (2, 'b'), (3, 'c'), (4, 'd')`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3, Metric: vector.MetricInnerProduct}, sqlitevec.StateActive))
	corpus := map[int64]vector.Vector{
		1: {3, 10000, 0},
		2: {2, 0, 10000},
		3: {1, 0, 0},
		4: {0, 1, 0},
	}
	for doc, v := range corpus {
		require.NoError(t, store.SaveVectors(ctx, 1, doc, nil, []vector.ChunkVector{{ChunkIndex: 0, Vector: v}}))
	}
	want := []float32{3, 2, 1, 0}
	for search, hits := range searchEveryWay(t, db, store, vector.MetricInnerProduct, vector.Vector{1, 0, 0}, len(want)) {
		require.Len(t, hits, len(want), "%s search", search)
		for i, hit := range hits {
			assert.Equal(t, int64(i+1), hit.Doc, "%s search, rank %d", search, i)
			assert.InDelta(t, want[i], hit.Score, 0.01, "%s search, document %d", search, hit.Doc)
		}
	}
}

// TestInnerProductScoresZeroVectorsAsZero covers vectors with no cosine
// distance: a stored zero vector, and a zero query.
func TestInnerProductScoresZeroVectorsAsZero(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, store := setup(t)
	_, err := db.ExecContext(ctx, `INSERT INTO messages (id, body) VALUES (1, 'a'), (2, 'b')`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3, Metric: vector.MetricInnerProduct}, sqlitevec.StateActive))
	require.NoError(t, store.SaveVectors(ctx, 1, 1, nil, []vector.ChunkVector{{Vector: vector.Vector{0, 0, 0}}}))
	require.NoError(t, store.SaveVectors(ctx, 1, 2, nil, []vector.ChunkVector{{Vector: vector.Vector{2, 0, 0}}}))
	for _, tc := range []struct {
		query vector.Vector
		docs  []int64
		want  []float32
	}{
		{vector.Vector{1, 0, 0}, []int64{2, 1}, []float32{2, 0}},
		{vector.Vector{0, 0, 0}, []int64{1, 2}, []float32{0, 0}},
	} {
		for search, hits := range searchEveryWay(t, db, store, vector.MetricInnerProduct, tc.query, 2) {
			require.Len(t, hits, 2, "%s search for %v", search, tc.query)
			for i, hit := range hits {
				assert.Equal(t, tc.docs[i], hit.Doc, "%s search for %v, rank %d", search, tc.query, i)
				assert.InDelta(t, tc.want[i], hit.Score, 1e-6, "%s search for %v, document %d", search, tc.query, hit.Doc)
			}
		}
	}
}

// searchEveryWay ranks a generation's documents through the ordinary,
// windowed and filtered searches, which build their statements separately.
// The windowed search returns limit-1 hits plus its probe as the last hit.
func searchEveryWay(t *testing.T, db *sql.DB, store *sqlitevec.Store[int64, int64], metric vector.Metric, query vector.Vector, limit int) map[string][]vector.Hit[int64] {
	t.Helper()
	ctx := t.Context()
	hits, err := store.QueryGeneration(ctx, 1, query, limit)
	require.NoError(t, err)
	slicesStableByScore(hits)

	window, err := store.QueryGenerationWindow(ctx, 1, query, limit-1)
	require.NoError(t, err)
	require.True(t, window.HasProbe)
	slicesStableByScore(window.Hits)
	// The probe carries no document; it can only be the one the window left out.
	probe := vector.Hit[int64]{Score: window.ProbeScore}
	for doc := int64(1); doc <= int64(limit); doc++ {
		if !slices.ContainsFunc(window.Hits, func(hit vector.Hit[int64]) bool { return hit.Doc == doc }) {
			probe.Doc = doc
		}
	}

	q, err := store.BuildFilteredQuery(ctx, db, 1, query, sqlitevec.FilteredQuery{ResultLimit: limit})
	require.NoError(t, err)
	filtered, err := q.All(ctx, db, func(rows *sql.Rows) (vector.Hit[int64], error) {
		var hit vector.Hit[int64]
		var distance float64
		if err := rows.Scan(&hit.Doc, &hit.ChunkIndex, &hit.Revision, &distance); err != nil {
			return hit, err
		}
		score, err := metric.ScoreFromDistance(distance)
		hit.Score = score
		return hit, err
	})
	require.NoError(t, err)
	return map[string][]vector.Hit[int64]{
		"ordinary": hits,
		"window":   append(window.Hits, probe),
		"filtered": filtered,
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

func TestWALSnapshotReaderSurvivesConcurrentMetricColumnUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "wal.db")
	walDSN := path + "?_journal_mode=WAL&_pragma=journal_mode(WAL)"
	writeDB, err := openSQLiteTestDB(t, walDSN)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, writeDB.Close()) })
	var mode string
	require.NoError(t, writeDB.QueryRowContext(ctx, `PRAGMA journal_mode=WAL`).Scan(&mode))
	require.Equal(t, "wal", strings.ToLower(mode))
	_, err = writeDB.ExecContext(ctx, `CREATE TABLE messages (id INTEGER PRIMARY KEY, body TEXT, embed_gen INTEGER);
INSERT INTO messages (id, body) VALUES (1, 'a');`)
	require.NoError(t, err)
	schema := sqlitevec.Schema{
		DocsTable: "messages", IDColumn: "id", ContentColumn: "body", EmbedGenColumn: "embed_gen", VectorsPrefix: "message_vectors",
	}
	writer, err := sqlitevec.New[int64, int64](ctx, writeDB, schema)
	require.NoError(t, err)
	require.NoError(t, writer.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	require.NoError(t, writer.SaveVectors(ctx, 1, 1, nil, []vector.ChunkVector{{Vector: vector.Vector{1, 0, 0}}}))
	_, err = writeDB.ExecContext(ctx, `ALTER TABLE message_vectors_generations DROP COLUMN metric`)
	require.NoError(t, err)

	readDB, err := openSQLiteTestDB(t, walDSN+"&_query_only=1&_pragma=query_only(ON)")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, readDB.Close()) })
	readStore, err := sqlitevec.New[int64, int64](ctx, readDB, schema)
	require.NoError(t, err)

	// Reader A pins a WAL snapshot before the metric column exists.
	txA, err := readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = txA.Rollback() }()
	var count int
	require.NoError(t, txA.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages`).Scan(&count))

	// A writer adds the metric column and another query on readStore warms s.metricColumn.
	_, err = sqlitevec.New[int64, int64](ctx, writeDB, schema)
	require.NoError(t, err)
	_, err = readStore.Generations(ctx)
	require.NoError(t, err)

	// Reader A's older WAL snapshot must still build filtered queries and read chunks without "no such column: metric".
	q, err := readStore.BuildFilteredQuery(ctx, txA, 1, vector.Vector{1, 0, 0}, sqlitevec.FilteredQuery{ResultLimit: 1})
	require.NoError(t, err)
	rows, err := txA.QueryContext(ctx, q.SQL, q.Args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	require.True(t, rows.Next())
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	chunks, err := readStore.ReadChunks(ctx, txA, 1, 1)
	require.NoError(t, err)
	require.Len(t, chunks, 1)

	// Nil transactions fail cleanly without panicking.
	require.ErrorContains(t, writer.SaveDocumentsTx(ctx, nil, 1, nil), "nil transaction")
	require.ErrorContains(t, writer.DeleteVectorsTx(ctx, nil, 1), "nil transaction")
}

func TestRolledBackMetricUpgradeDoesNotPoisonCache(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, err := openSQLiteTestDB(t, ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	_, err = db.ExecContext(ctx, `CREATE TABLE messages (id INTEGER PRIMARY KEY, body TEXT, embed_gen INTEGER);
INSERT INTO messages (id, body) VALUES (1, 'a');`)
	require.NoError(t, err)
	schema := sqlitevec.Schema{
		DocsTable: "messages", IDColumn: "id", ContentColumn: "body", EmbedGenColumn: "embed_gen", VectorsPrefix: "message_vectors",
	}
	writer, err := sqlitevec.New[int64, int64](ctx, db, schema)
	require.NoError(t, err)
	require.NoError(t, writer.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	_, err = db.ExecContext(ctx, `ALTER TABLE message_vectors_generations DROP COLUMN metric`)
	require.NoError(t, err)

	// Open a store while query_only prevents New from adding the metric column,
	// then make the connection writable again.
	_, err = db.ExecContext(ctx, `PRAGMA query_only = ON`)
	require.NoError(t, err)
	store, err := sqlitevec.New[int64, int64](ctx, db, schema)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `PRAGMA query_only = OFF`)
	require.NoError(t, err)

	// EnsureGeneration runs ALTER TABLE inside its transaction, then rolls back
	// on the fingerprint conflict with generation 1. The metric column is rolled
	// back too, so subsequent autocommit reads on store must not assume it exists.
	err = store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3, Metric: vector.MetricL2}, sqlitevec.StateActive)
	require.ErrorContains(t, err, "different model fingerprint")

	gens, err := store.Generations(ctx)
	require.NoError(t, err)
	require.Len(t, gens, 1)
	assert.Equal(t, vector.MetricCosine, gens[0].Metric)
}

func TestQueryGenerationRejectsNonPositiveLimit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, metric := range []vector.Metric{vector.MetricCosine, vector.MetricL2, vector.MetricInnerProduct} {
		t.Run(string(metric), func(t *testing.T) {
			t.Parallel()
			_, store := setupMetricStore(t, metric)
			for _, limit := range []int{0, -1} {
				_, err := store.QueryGeneration(ctx, 1, vector.Vector{1, 0, 0}, limit)
				require.ErrorContains(t, err, "must be positive")
			}
		})
	}
}
