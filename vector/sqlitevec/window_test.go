package sqlitevec_test

import (
	"database/sql"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/search/sqlquery"
	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/sqlitevec"
)

func TestQueryGenerationWindowPrefixRequiresObservedWindow(t *testing.T) {
	var zero sqlitevec.Window[int64]
	_, ok := zero.Prefix(1)
	assert.False(t, ok)
	w := sqlitevec.Window[int64]{Hits: []vector.Hit[int64]{{Doc: 1}}}
	_, ok = w.Prefix(1)
	assert.False(t, ok)

	_, store := setup(t)
	require.NoError(t, store.EnsureGeneration(t.Context(), 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	empty, err := store.QueryGenerationWindow(t.Context(), 1, vector.Vector{1, 0, 0}, 2)
	require.NoError(t, err)
	hits, ok := empty.Prefix(1)
	assert.True(t, ok)
	assert.Empty(t, hits)
}

func TestQueryGenerationWindowPrefixCopiesBlobRevisions(t *testing.T) {
	ctx := t.Context()
	db, err := openSQLiteTestDB(t, filepath.Join(t.TempDir(), "vec.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	_, err = db.ExecContext(ctx, `CREATE TABLE messages (id INTEGER PRIMARY KEY, body TEXT, embed_gen INTEGER, rev BLOB NOT NULL);
INSERT INTO messages (id, body, rev) VALUES (1, 'a', x'0102'), (2, 'b', x'0304')`)
	require.NoError(t, err)
	store, err := sqlitevec.New[int64, int64](ctx, db, sqlitevec.Schema{DocsTable: "messages", IDColumn: "id", ContentColumn: "body", EmbedGenColumn: "embed_gen", RevisionColumn: "rev", VectorsPrefix: "message_vectors"})
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	for id, v := range []vector.Vector{{1, 0, 0}, {0, 1, 0}} {
		require.NoError(t, store.SaveVectors(ctx, 1, int64(id+1), []byte{byte(2*id + 1), byte(2*id + 2)}, []vector.ChunkVector{{ChunkIndex: 0, Vector: v}}))
	}
	query := vector.Vector{1, 0, 0}
	w, err := store.QueryGenerationWindow(ctx, 1, query, 3)
	require.NoError(t, err)
	require.Len(t, w.Hits, 2)
	w.Hits[0].Revision.([]byte)[0] = 99
	first, ok := w.Prefix(1)
	require.True(t, ok)
	require.Equal(t, []byte{1, 2}, first[0].Revision)
	first[0].Revision.([]byte)[1] = 99
	second, ok := w.Prefix(1)
	require.True(t, ok)
	fresh, err := store.QueryGeneration(ctx, 1, query, 1)
	require.NoError(t, err)
	assert.Equal(t, fresh, second)
}

func TestQueryGenerationWindowReportsRawProbePastFilteredRows(t *testing.T) {
	ctx := t.Context()
	db, store := setupWithRevision(t)
	_, err := db.ExecContext(ctx, `INSERT INTO messages (id, body, last_modified) VALUES (1, 'a cat sat', 1), (2, 'a cat slept', 1)`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	_, err = vector.Fill(ctx, store, 1, topicEncoder())
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE messages SET last_modified = 2 WHERE id = 1; DELETE FROM messages WHERE id = 2`)
	require.NoError(t, err)

	w, err := store.QueryGenerationWindow(ctx, 1, vector.Vector{1, 0, 0}, 1)
	require.NoError(t, err)
	assert.Empty(t, w.Hits, "stale and deleted candidates are filtered")
	assert.True(t, w.HasProbe, "the raw candidate beyond the boundary remains observable")
}

func TestQueryGenerationWindowPrefixMatchesFreshQueries(t *testing.T) {
	ctx := t.Context()
	db, store := setupWithRevision(t)
	_, err := db.ExecContext(ctx, `INSERT INTO messages (id, body, last_modified) VALUES (1, 'a', 1), (2, 'b', 1), (3, 'c', 1), (4, 'd', 1), (5, 'e', 1), (6, 'f', 1)`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	for id, v := range []vector.Vector{{1, 0, 0}, {1, 0, 0}, {0, 1, 0}, {0, 1, 0}, {-1, 0, 0}, {-1, 0, 0}} {
		require.NoError(t, store.SaveVectors(ctx, 1, int64(id+1), int64(1), []vector.ChunkVector{{ChunkIndex: id, Vector: v}}))
	}
	_, err = db.ExecContext(ctx, `UPDATE messages SET last_modified = 2 WHERE id = 2; DELETE FROM messages WHERE id = 3`)
	require.NoError(t, err)
	query := vector.Vector{1, 0, 0}

	w, err := store.QueryGenerationWindow(ctx, 1, query, 4)
	require.NoError(t, err)
	require.True(t, w.HasProbe)
	for k, want := range []bool{false, true, false, true, true} {
		hits, ok := w.Prefix(k + 1)
		require.Equal(t, want, ok, "limit %d", k+1)
		if !ok {
			assert.Nil(t, hits)
			continue
		}
		fresh, err := store.QueryGeneration(ctx, 1, query, k+1)
		require.NoError(t, err)
		assert.Equal(t, fresh, hits)
	}
	_, ok := w.Prefix(0)
	assert.False(t, ok)
	_, ok = w.Prefix(6)
	assert.False(t, ok)

	short, err := store.QueryGenerationWindow(ctx, 1, query, 10)
	require.NoError(t, err)
	assert.False(t, short.HasProbe)
	short.HasProbe = true
	hits, ok := short.Prefix(100)
	require.True(t, ok)
	fresh, err := store.QueryGeneration(ctx, 1, query, 100)
	require.NoError(t, err)
	assert.Equal(t, fresh, hits)
}

func TestQueryGenerationWindowPrefixMatchesSameWidthWithTies(t *testing.T) {
	ctx := t.Context()
	db, store := setupWithRevision(t)
	_, err := db.ExecContext(ctx, `INSERT INTO messages (id, body, last_modified) VALUES (1, 'a', 1)`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	chunks := make([]vector.ChunkVector, 120)
	for i := range chunks {
		chunks[i] = vector.ChunkVector{ChunkIndex: i, Vector: vector.Vector{1, 0, 0}}
	}
	require.NoError(t, store.SaveVectors(ctx, 1, 1, int64(1), chunks))
	query := vector.Vector{1, 0, 0}
	w, err := store.QueryGenerationWindow(ctx, 1, query, 99)
	require.NoError(t, err)
	require.True(t, w.HasProbe)
	fresh, err := store.QueryGeneration(ctx, 1, query, 100)
	require.NoError(t, err)
	hits, ok := w.Prefix(100)
	require.True(t, ok)
	assert.Equal(t, fresh, hits)
	_, ok = w.Prefix(99)
	assert.False(t, ok)
	w.HasProbe = false
	hits, ok = w.Prefix(100)
	require.True(t, ok)
	assert.Equal(t, fresh, hits)
	_, ok = w.Prefix(101)
	assert.False(t, ok)
}

func TestQueryGenerationWindowPrefixDeclinesMissingDistance(t *testing.T) {
	ctx := t.Context()
	db, store := setupWithRevision(t)
	_, err := db.ExecContext(ctx, `INSERT INTO messages (id, body, last_modified) VALUES (1, 'a', 1), (2, 'b', 1), (3, 'c', 1)`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	for id, v := range []vector.Vector{{0, 1, 0}, {0, 0, 0}, {1, 0, 0}} {
		require.NoError(t, store.SaveVectors(ctx, 1, int64(id+1), int64(1), []vector.ChunkVector{{ChunkIndex: 0, Vector: v}}))
	}
	_, err = db.ExecContext(ctx, `DELETE FROM messages WHERE id = 2`)
	require.NoError(t, err)
	w, err := store.QueryGenerationWindow(ctx, 1, vector.Vector{1, 0, 0}, 2)
	require.NoError(t, err)
	require.True(t, w.HasProbe)
	require.Len(t, w.Hits, 1)
	assert.Equal(t, int64(3), w.Hits[0].Doc)
	hits, ok := w.Prefix(2)
	assert.False(t, ok)
	assert.Nil(t, hits)
}

func TestQueryGenerationWindowPrefixSurvivesInPlaceFiltering(t *testing.T) {
	_, store := setupMetricStore(t, vector.MetricL2)
	ctx := t.Context()
	for _, windowLimit := range []int{3, 10} {
		w, err := store.QueryGenerationWindow(ctx, 1, metricQuery, windowLimit)
		require.NoError(t, err)
		fresh, err := store.QueryGeneration(ctx, 1, metricQuery, 2)
		require.NoError(t, err)
		w.Hits = slices.DeleteFunc(w.Hits, func(hit vector.Hit[int64]) bool { return hit.Doc == fresh[0].Doc })
		hits, ok := w.Prefix(2)
		require.True(t, ok)
		assert.Equal(t, fresh, hits)
		if !w.HasProbe {
			fresh, err = store.QueryGeneration(ctx, 1, metricQuery, 10)
			require.NoError(t, err)
			hits, ok = w.Prefix(10)
			require.True(t, ok)
			assert.Equal(t, fresh, hits)
		}
	}
}

func TestBuildCandidateQueryComposesAndAppliesFilterBeforeResultLimit(t *testing.T) {
	ctx := t.Context()
	db, store := setupWithRevision(t)
	_, err := db.ExecContext(ctx, `INSERT INTO messages (id, body, last_modified) VALUES (1, 'a cat sat', 1), (2, 'a dog ran', 1)`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	_, err = vector.Fill(ctx, store, 1, topicEncoder())
	require.NoError(t, err)

	// The lookup and the query share the caller's transaction.
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = store.BuildCandidateQuery(ctx, tx, 99, vector.Vector{1, 0, 0}, sqlitevec.CandidateQuery{CandidateLimit: 1})
	require.ErrorIs(t, err, sqlitevec.ErrGenerationNotFound)
	q, err := store.BuildCandidateQuery(ctx, tx, 1, vector.Vector{1, 0, 0}, sqlitevec.CandidateQuery{
		CandidateLimit:  2,
		ExtraSourceCols: []sqlquery.Column{{Name: "body", As: "text"}},
		ResultLimit:     1,
		SourcePredicate: sqlquery.Predicate{SQL: "d.id = ?", Args: []any{int64(2)}},
	})
	require.NoError(t, err)
	full, err := q.RawWindow(ctx, db)
	require.NoError(t, err)
	assert.True(t, full, "the raw neighbor window was full even though the filter keeps one row")
	// Compose the generated relation while preserving its binding order.
	q.SQL = "SELECT doc_key, chunk_index, revision, distance, text FROM (" + q.SQL + ") AS matches ORDER BY distance, doc_key"
	narrow, err := store.BuildCandidateQuery(ctx, tx, 1, vector.Vector{1, 0, 0}, sqlitevec.CandidateQuery{
		CandidateLimit: 1, ResultLimit: 1,
		SourcePredicate: sqlquery.Predicate{SQL: "d.id = ?", Args: []any{int64(2)}},
	})
	require.NoError(t, err)
	type result struct {
		doc      int64
		chunk    int
		revision int64
		distance float64
		text     string
	}
	results, err := q.All(ctx, tx, func(rows *sql.Rows) (result, error) {
		var r result
		err := rows.Scan(&r.doc, &r.chunk, &r.revision, &r.distance, &r.text)
		if err != nil {
			return r, err
		}
		if _, err := sqlitevec.ScoreFromDistance(r.distance); err != nil {
			return r, err
		}
		return r, nil
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, int64(2), results[0].doc)
	assert.Equal(t, 0, results[0].chunk)
	assert.Equal(t, int64(1), results[0].revision)
	assert.Equal(t, "a dog ran", results[0].text)

	// The smaller raw window contains only the cat, which the predicate
	// excludes. It does not expand to fetch the eligible dog document.
	results, err = narrow.All(ctx, tx, func(rows *sql.Rows) (result, error) {
		var r result
		var distance float64
		err := rows.Scan(&r.doc, &r.chunk, &r.revision, &distance)
		if err != nil {
			return r, err
		}
		if _, err := sqlitevec.ScoreFromDistance(distance); err != nil {
			return r, err
		}
		return r, nil
	})
	require.NoError(t, err)
	require.Empty(t, results)
}

func TestBuildCandidateQueryRawWindowCountsOnlyItsGeneration(t *testing.T) {
	ctx := t.Context()
	db, store := setupWithRevision(t)
	_, err := db.ExecContext(ctx, `INSERT INTO messages (id, body, last_modified) VALUES (1, 'a cat sat', 1), (2, 'a dog ran', 1)`)
	require.NoError(t, err)
	model := vector.Generation{Model: "m", Dimensions: 3}
	require.NoError(t, store.EnsureGeneration(ctx, 1, model, sqlitevec.StateActive))
	_, err = vector.Fill(ctx, store, 1, topicEncoder())
	require.NoError(t, err)

	_, err = db.ExecContext(ctx, `DELETE FROM messages WHERE id = 2`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 2, model, sqlitevec.StateBuilding))
	_, err = vector.Fill(ctx, store, 2, topicEncoder())
	require.NoError(t, err)
	// Source changes leave the raw neighbors occupying their original slots.
	_, err = db.ExecContext(ctx, `UPDATE messages SET last_modified = 2 WHERE id = 1`)
	require.NoError(t, err)

	for _, tc := range []struct {
		name  string
		gen   int64
		limit int
		full  bool
	}{
		{name: "exact capacity with stale and deleted sources", gen: 1, limit: 2, full: true},
		{name: "short window", gen: 1, limit: 3, full: false},
		{name: "second generation full", gen: 2, limit: 1, full: true},
		{name: "other generation rows do not fill window", gen: 2, limit: 2, full: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, err := store.BuildCandidateQuery(t.Context(), db, tc.gen, vector.Vector{1, 0, 0}, sqlitevec.CandidateQuery{CandidateLimit: tc.limit})
			require.NoError(t, err)
			full, err := q.RawWindow(t.Context(), db)
			require.NoError(t, err)
			assert.Equal(t, tc.full, full)
		})
	}
}

func TestQueryGenerationWindowReturnsRevisionAndExhaustion(t *testing.T) {
	ctx := t.Context()
	db, store := setupWithRevision(t)
	_, err := db.ExecContext(ctx, `INSERT INTO messages (id, body, last_modified) VALUES (1, 'a cat sat', 1)`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	_, err = vector.Fill(ctx, store, 1, topicEncoder())
	require.NoError(t, err)

	w, err := store.QueryGenerationWindow(ctx, 1, vector.Vector{1, 0, 0}, 1)
	require.NoError(t, err)
	require.Len(t, w.Hits, 1)
	require.Equal(t, int64(1), w.Hits[0].Doc)
	require.Equal(t, int64(1), w.Hits[0].Revision)
	require.False(t, w.HasProbe)
	hits, err := store.QueryGeneration(ctx, 1, vector.Vector{1, 0, 0}, 1)
	require.NoError(t, err)
	require.Equal(t, w.Hits, hits, "ordinary and window queries share revision-bearing results")
}

func TestQueryGenerationWindowRejectsANonpositiveLimit(t *testing.T) {
	_, store := setupWithRevision(t)
	require.NoError(t, store.EnsureGeneration(t.Context(), 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	for _, limit := range []int{0, -1} {
		_, err := store.QueryGenerationWindow(t.Context(), 1, vector.Vector{1, 0, 0}, limit)
		require.ErrorContains(t, err, "window limit must be positive")
	}
}
