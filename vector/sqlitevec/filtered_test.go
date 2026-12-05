package sqlitevec_test

import (
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/search/sqlquery"
	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/sqlitevec"
)

func TestFilteredQueryFiltersAndGroupsBeforeLimit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, store := setupWithRevision(t)
	_, err := db.ExecContext(ctx, `ALTER TABLE messages ADD COLUMN parent_id INTEGER NOT NULL DEFAULT 1;
        ALTER TABLE messages ADD COLUMN eligible INTEGER NOT NULL DEFAULT 0;
        WITH RECURSIVE numbers(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM numbers WHERE n < 20)
        INSERT INTO messages (id, body, last_modified) SELECT n, 'cat', 1 FROM numbers;
        INSERT INTO messages (id, body, last_modified, parent_id, eligible) VALUES
        (21, 'cat', 1, 2, 1), (22, 'cat', 1, 3, 1);`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	_, err = vector.Fill(ctx, store, 1, topicEncoder())
	require.NoError(t, err)
	for _, tc := range []struct {
		name  string
		query sqlitevec.FilteredQuery
		want  []int64
	}{
		{"filter first", sqlitevec.FilteredQuery{ResultLimit: 2, SourcePredicate: sqlquery.Predicate{SQL: "d.eligible = ?", Args: []any{1}}}, []int64{21, 22}},
		{"group first", sqlitevec.FilteredQuery{ResultLimit: 2, GroupColumn: "parent_id"}, []int64{1, 21}},
		{"filter and group", sqlitevec.FilteredQuery{ResultLimit: 2, GroupColumn: "parent_id", SourcePredicate: sqlquery.Predicate{SQL: "d.eligible = ?", Args: []any{1}}}, []int64{21, 22}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			q, err := store.BuildFilteredQuery(ctx, db, 1, vector.Vector{1, 0, 0}, tc.query)
			require.NoError(t, err)
			// Verify the query plan scores all eligible rows by rowid lookup on vec0
			// rather than scanning a bounded vec0 KNN (MATCH) candidate window.
			planRows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q.SQL, q.Args...)
			require.NoError(t, err)
			defer func() { require.NoError(t, planRows.Close()) }()
			var plan []string
			for planRows.Next() {
				var id, parent, unused int
				var detail string
				require.NoError(t, planRows.Scan(&id, &parent, &unused, &detail))
				plan = append(plan, detail)
			}
			require.NoError(t, planRows.Err())
			planText := strings.Join(plan, "\n")
			eligibleScan := slices.IndexFunc(plan, func(d string) bool { return strings.Contains(d, "SCAN e") })
			vecLookup := slices.IndexFunc(plan, func(d string) bool { return strings.Contains(d, "SCAN v VIRTUAL TABLE") })
			assert.Contains(t, planText, "MATERIALIZE eligible", "expected eligible CTE to be materialized before scoring:\n%s", planText)
			require.GreaterOrEqual(t, eligibleScan, 0, "expected SCAN e driving exact scoring:\n%s", planText)
			require.GreaterOrEqual(t, vecLookup, 0, "expected vec0 rowid lookup:\n%s", planText)
			assert.Less(t, eligibleScan, vecLookup, "eligible rows must drive vec0 point lookup instead of a global KNN scan:\n%s", planText)
			assert.NotContains(t, strings.ToUpper(q.SQL), " MATCH ", "filtered query must not use a bounded vec0 KNN MATCH window")
			q.SQL = "SELECT doc_key FROM (" + q.SQL + ") ORDER BY distance, doc_key"
			ids, err := q.All(ctx, db, func(rows *sql.Rows) (int64, error) {
				var id int64
				err := rows.Scan(&id)
				return id, err
			})
			require.NoError(t, err)
			assert.Equal(t, tc.want, ids)
		})
	}
}

func TestFilteredQueryDocumentsProbeKeysInsteadOfScanning(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, store := setup(t)
	_, err := db.ExecContext(ctx, `ALTER TABLE messages ADD COLUMN eligible INTEGER NOT NULL DEFAULT 1;
        WITH RECURSIVE numbers(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM numbers WHERE n < 512)
        INSERT INTO messages (id, body) SELECT n, CASE WHEN n % 2 = 0 THEN 'cat' ELSE 'dog' END FROM numbers;
        UPDATE messages SET eligible = 0 WHERE id = 8;`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	_, err = vector.Fill(ctx, store, 1, topicEncoder())
	require.NoError(t, err)

	query := sqlitevec.FilteredQuery{
		ResultLimit: 10, Documents: []any{int64(3), int64(4), int64(8), int64(4)},
		SourcePredicate: sqlquery.Predicate{SQL: "d.eligible = ?", Args: []any{1}},
	}
	q, err := store.BuildFilteredQuery(ctx, db, 1, vector.Vector{1, 0, 0}, query)
	require.NoError(t, err)
	ids, err := q.All(ctx, db, func(rows *sql.Rows) (int64, error) {
		var id int64
		var chunk int
		var revision any
		var distance float64
		err := rows.Scan(&id, &chunk, &revision, &distance)
		return id, err
	})
	require.NoError(t, err)
	assert.Equal(t, []int64{4, 3}, ids, "only listed, eligible documents, each once, nearest first")

	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q.SQL, q.Args...)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var probes int
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		assert.NotContains(t, detail, "SCAN c", "listed documents must not scan the chunk map")
		if strings.Contains(detail, "SEARCH c ") {
			assert.Contains(t, detail, "message_vectors_chunks_by_doc_numeric", detail)
			probes++
		}
	}
	require.NoError(t, rows.Err())
	assert.Positive(t, probes)
}

func TestFilteredQueryUsesCurrentSnapshotAndRetainsEvidence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, store := setupWithRevision(t)
	_, err := db.ExecContext(ctx, `ALTER TABLE messages ADD COLUMN parent_id INTEGER NOT NULL DEFAULT 1;
        INSERT INTO messages (id, body, last_modified, parent_id) VALUES
        (1, 'dog', 1, 1), (2, 'dogcat', 1, 1), (3, 'cat', 1, 2), (4, 'cat', 1, 3);`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	_, err = vector.Fill(ctx, store, 1, topicEncoder(), vector.WithFillSplit[int64](vector.SplitOptions{MaxRunes: 3}))
	require.NoError(t, err)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `UPDATE messages SET last_modified = 2 WHERE id = 3; DELETE FROM messages WHERE id = 4`)
	require.NoError(t, err)
	q, err := store.BuildFilteredQuery(ctx, tx, 1, vector.Vector{1, 0, 0}, sqlitevec.FilteredQuery{ResultLimit: 2, GroupColumn: "parent_id"})
	require.NoError(t, err)
	type evidence struct {
		doc      int64
		chunk    int
		revision int64
		distance float64
	}
	hits, err := q.All(ctx, tx, func(rows *sql.Rows) (evidence, error) {
		var hit evidence
		err := rows.Scan(&hit.doc, &hit.chunk, &hit.revision, &hit.distance)
		return hit, err
	})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, evidence{doc: 2, chunk: 1, revision: 1}, hits[0])
}

func TestBuildFilteredQueryFloat32DocumentKey(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, err := openSQLiteTestDB(t, ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	_, err = db.ExecContext(ctx, `CREATE TABLE items (id REAL PRIMARY KEY, body TEXT, embed_gen INTEGER)`)
	require.NoError(t, err)
	key := float32(0.1)
	_, err = db.ExecContext(ctx, `INSERT INTO items (id, body) VALUES (?, 'tenth')`, key)
	require.NoError(t, err)

	store, err := sqlitevec.New[float32, int64](ctx, db, sqlitevec.Schema{
		DocsTable: "items", IDColumn: "id", ContentColumn: "body", EmbedGenColumn: "embed_gen", VectorsPrefix: "item_vectors",
	})
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	require.NoError(t, store.SaveVectors(ctx, 1, key, nil, []vector.ChunkVector{{ChunkIndex: 0, Vector: vector.Vector{1, 0, 0}}}))

	q, err := store.BuildFilteredQuery(ctx, db, 1, vector.Vector{1, 0, 0}, sqlitevec.FilteredQuery{
		ResultLimit: 5,
		Documents:   []any{key},
	})
	require.NoError(t, err)
	rows, err := db.QueryContext(ctx, q.SQL, q.Args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	require.True(t, rows.Next(), "float32 document key must match its SQLite float64 binding")
	var got float32
	var chunk int
	var rev any
	var dist float64
	require.NoError(t, rows.Scan(&got, &chunk, &rev, &dist))
	assert.InDelta(t, key, got, 1e-7)
	assert.False(t, rows.Next())
	require.NoError(t, rows.Err())

	type namedFloat32 float32
	qNamed, err := store.BuildFilteredQuery(ctx, db, 1, vector.Vector{1, 0, 0}, sqlitevec.FilteredQuery{
		ResultLimit: 5,
		Documents:   []any{namedFloat32(key)},
	})
	require.NoError(t, err)
	namedRows, err := db.QueryContext(ctx, qNamed.SQL, qNamed.Args...)
	require.NoError(t, err)
	defer func() { _ = namedRows.Close() }()
	require.True(t, namedRows.Next(), "named float32 document key must match its SQLite float64 binding")
	require.NoError(t, namedRows.Scan(&got, &chunk, &rev, &dist))
	assert.InDelta(t, key, got, 1e-7)
	assert.False(t, namedRows.Next())
	require.NoError(t, namedRows.Err())
}
