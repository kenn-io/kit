package sqlitevec_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/search/sqlquery"
	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/sqlitevec"
)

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
	require.Len(t, w.Raw, 2)
	assert.Nil(t, w.Raw[0].Hit)
	assert.Nil(t, w.Raw[1].Hit)
	assert.InDelta(t, w.Raw[0].Score, w.Raw[1].Score, 0)
	assert.InDelta(t, w.ProbeScore, w.Raw[1].Score, 0)
}

func TestQueryGenerationWindowPrefixMatchesFreshQueries(t *testing.T) {
	ctx := t.Context()
	db, store := setupWithRevision(t)
	_, err := db.ExecContext(ctx, `INSERT INTO messages (id, body, last_modified) VALUES (1, 'a', 1), (2, 'b', 1), (3, 'c', 1), (4, 'd', 1), (5, 'e', 1)`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	for id, v := range []vector.Vector{{1, 0, 0}, {1, 0, 0}, {0, 1, 0}, {0, 1, 0}, {-1, 0, 0}} {
		require.NoError(t, store.SaveVectors(ctx, 1, int64(id+1), int64(1), []vector.ChunkVector{{ChunkIndex: id, Vector: v}}))
	}
	_, err = db.ExecContext(ctx, `UPDATE messages SET last_modified = 2 WHERE id = 2; DELETE FROM messages WHERE id = 3`)
	require.NoError(t, err)
	query := vector.Vector{1, 0, 0}

	w, err := store.QueryGenerationWindow(ctx, 1, query, 4)
	require.NoError(t, err)
	require.Len(t, w.Raw, 5)
	require.True(t, w.HasProbe)
	require.NotNil(t, w.Raw[4].Hit)
	assert.InDelta(t, w.Raw[4].Score, w.ProbeScore, 0)
	certified, declined := 0, 0
	for k := 1; k <= len(w.Raw); k++ {
		hits, ok := w.Prefix(k)
		if !ok {
			declined++
			continue
		}
		certified++
		fresh, err := store.QueryGeneration(ctx, 1, query, k)
		require.NoError(t, err)
		assert.Equal(t, fresh, hits)
	}
	assert.Positive(t, certified)
	assert.Positive(t, declined)
	_, ok := w.Prefix(0)
	assert.False(t, ok)
	_, ok = w.Prefix(len(w.Raw) + 1)
	assert.False(t, ok)

	short, err := store.QueryGenerationWindow(ctx, 1, query, 4095)
	require.NoError(t, err)
	assert.False(t, short.HasProbe)
	assert.Equal(t, w.Raw, short.Raw)
	hits, ok := short.Prefix(100)
	require.True(t, ok)
	fresh, err := store.QueryGeneration(ctx, 1, query, 100)
	require.NoError(t, err)
	assert.Equal(t, fresh, hits)
}

func TestQueryGenerationWindowPrefixDeclinesTiedCutoff(t *testing.T) {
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
	w, err := store.QueryGenerationWindow(ctx, 1, query, 110)
	require.NoError(t, err)
	hits, ok := w.Prefix(100)
	assert.False(t, ok)
	assert.Nil(t, hits)
	fresh, err := store.QueryGeneration(ctx, 1, query, 100)
	require.NoError(t, err)
	assert.Len(t, fresh, 100)
}

func TestQueryGenerationWindowFullCapacity(t *testing.T) {
	ctx := t.Context()
	db, store := setupWithRevision(t)
	_, err := db.ExecContext(ctx, `INSERT INTO messages (id, body, last_modified) VALUES (1, 'a', 1)`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	chunks := make([]vector.ChunkVector, 4096)
	for i := range chunks {
		chunks[i] = vector.ChunkVector{ChunkIndex: i, Vector: vector.Vector{1, 0, 0}}
	}
	require.NoError(t, store.SaveVectors(ctx, 1, 1, int64(1), chunks))
	query := vector.Vector{1, 0, 0}
	w, err := store.QueryGenerationWindow(ctx, 1, query, 4095)
	require.NoError(t, err)
	require.Len(t, w.Raw, 4096)
	require.Len(t, w.Hits, 4095)
	require.True(t, w.HasProbe)
	require.NotNil(t, w.Raw[4095].Hit)
	hits := append([]vector.Hit[int64](nil), w.Hits...)
	hits = append(hits, *w.Raw[4095].Hit)
	fresh, err := store.QueryGeneration(ctx, 1, query, 4096)
	require.NoError(t, err)
	assert.Equal(t, fresh, hits)
	assert.InDelta(t, w.Raw[4095].Score, w.ProbeScore, 0)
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
