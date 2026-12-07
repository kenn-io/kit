package sqlitevec

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"

	"go.kenn.io/kit/search/sqlquery"
	"go.kenn.io/kit/vector"
)

// Window contains current candidates and the score of the next raw neighbor.
// HasProbe means more raw neighbors exist, not that more eligible results exist.
// Stale or deleted documents can occupy every slot, leaving Hits empty even
// when HasProbe is true. The probe is excluded from Hits but included in Raw,
// with its hit when current. Use Prefix to check whether raw slots reproduce a
// narrower search; a raw slice alone cannot establish that across tied scores.
type Window[K comparable] struct {
	Hits       []vector.Hit[K]
	ProbeScore float32
	HasProbe   bool
	// Raw contains every neighbor including the probe, in raw rank order.
	Raw []RawSlot[K]
}

// RawSlot records a neighbor's score and its hit when its source is current.
type RawSlot[K comparable] struct {
	Score float32
	Hit   *vector.Hit[K]
}

// Prefix returns the current hits from the first limit raw neighbors when they
// match a fresh QueryGeneration at that limit. If it returns false, use
// QueryGeneration instead. Both queries must use the same generation and source
// snapshot for their results to be comparable. Equal scores can represent
// distinct distances, so Prefix may decline a prefix that would match.
func (w Window[K]) Prefix(limit int) ([]vector.Hit[K], bool) {
	if limit < 1 || (limit >= len(w.Raw) && w.HasProbe) {
		return nil, false
	}
	if limit > len(w.Raw) {
		limit = len(w.Raw)
	}
	if limit < len(w.Raw) && w.Raw[limit-1].Score == w.Raw[limit].Score {
		return nil, false
	}
	var hits []vector.Hit[K]
	for _, slot := range w.Raw[:limit] {
		if slot.Hit != nil {
			hits = append(hits, *slot.Hit)
		}
	}
	return hits, true
}

// CandidateQuery describes a bounded chunk search in a single generation.
type CandidateQuery struct {
	// CandidateLimit bounds raw neighbors before freshness and source filters.
	CandidateLimit int
	// ResultLimit bounds eligible results within that window. Zero returns all
	// eligible candidates; it does not expand the raw candidate window.
	ResultLimit int
	// ExtraSourceCols follow doc_key, chunk_index, revision and distance.
	ExtraSourceCols []sqlquery.Column
	// SourcePredicate runs after the raw KNN limit but before ResultLimit and
	// is passed to SQLite unchanged. EXISTS predicates can constrain related
	// rows without multiplying candidates.
	SourcePredicate sqlquery.Predicate
}

// BuildCandidateQuery returns a composable SELECT with columns doc_key,
// chunk_index, revision, distance, then the requested source columns. Distance
// is the raw neighbor distance for the generation's metric; callers convert it
// with vector.Metric.ScoreFromDistance before storing a score. Equal distances
// use vector rowid order within the retrieved window. Outer queries must
// specify their own ordering.
//
// BuildCandidateQuery reads gen's layout on db, the caller's handle, so the
// lookup and the returned query can share one transaction. It does not use
// the store's own connection. Execute the returned query on the same handle.
// A short result does not establish exhaustion; QueryGenerationWindow exposes
// the raw boundary when a caller needs to expand the candidate window.
func (s *Store[K, G]) BuildCandidateQuery(ctx context.Context, db sqlquery.Queryer, gen G, query vector.Vector, q CandidateQuery) (sqlquery.Query, error) {
	if q.CandidateLimit <= 0 {
		return sqlquery.Query{}, errors.New("sqlitevec: candidate limit must be positive")
	}
	if q.ResultLimit < 0 || q.ResultLimit > q.CandidateLimit {
		return sqlquery.Query{}, errors.New("sqlitevec: result limit must be between zero and candidate limit")
	}
	predicate := strings.TrimSpace(q.SourcePredicate.SQL)
	if predicate == "" && len(q.SourcePredicate.Args) != 0 {
		return sqlquery.Query{}, errors.New("sqlitevec: source predicate arguments require SQL")
	}
	aliases := map[string]bool{"doc_key": true, "chunk_index": true, "revision": true, "score": true, "distance": true, "vec_rowid": true}
	var projection, columns strings.Builder
	for _, col := range q.ExtraSourceCols {
		alias := strings.ToLower(col.As)
		if !identifierPattern.MatchString(col.Name) || !identifierPattern.MatchString(col.As) || aliases[alias] {
			return sqlquery.Query{}, fmt.Errorf("sqlitevec: invalid or conflicting source column %q AS %q", col.Name, col.As)
		}
		aliases[alias] = true
		fmt.Fprintf(&projection, ", d.\"%s\" AS \"%s\"", col.Name, col.As)
		fmt.Fprintf(&columns, ", \"%s\"", col.As)
	}
	layout, err := s.lookupGenerationOn(ctx, db, gen)
	if err != nil {
		return sqlquery.Query{}, err
	}
	if len(query) != layout.dimension {
		return sqlquery.Query{}, fmt.Errorf("query has %d dimensions, generation expects %d", len(query), layout.dimension)
	}
	ordinal := layout.ordinal
	text := s.candidateCTEs(layout, projection.String(), predicate, false)
	text += " SELECT doc_key, chunk_index, revision, distance" + columns.String() + " FROM candidates ORDER BY distance, vec_rowid"
	args := append(layout.distanceArgs(query), q.CandidateLimit, ordinal)
	args = append(args, q.SourcePredicate.Args...)
	if q.ResultLimit > 0 {
		text += " LIMIT ?"
		args = append(args, q.ResultLimit)
	}
	// Chunk-map rows are written with vec0 rows, so a bounded count gives the
	// raw KNN window size without repeating the vector scan or filtering hits.
	rawSQL := fmt.Sprintf(`SELECT count(*) FROM (SELECT 1 FROM %s WHERE ordinal = ? LIMIT ?)`, s.chunksTable())
	rawArgs := []any{ordinal, q.CandidateLimit}
	limit := q.CandidateLimit
	return sqlquery.Query{
		SQL: text, Args: args,
		RawWindow: func(ctx context.Context, db sqlquery.Queryer) (bool, error) {
			rows, err := db.QueryContext(ctx, rawSQL, rawArgs...)
			if err != nil {
				return false, fmt.Errorf("sqlitevec: probe raw window: %w", err)
			}
			defer func() { _ = rows.Close() }()
			var n int
			if rows.Next() {
				if err := rows.Scan(&n); err != nil {
					return false, fmt.Errorf("sqlitevec: scan raw window: %w", err)
				}
			}
			if err := rows.Err(); err != nil {
				return false, fmt.Errorf("sqlitevec: read raw window: %w", err)
			}
			return n >= limit, nil
		},
	}, nil
}

// QueryGenerationWindow returns at most limit current candidates plus a raw
// boundary probe, using one materialized KNN scan. Revision, score and probe
// come from the same statement. limit must be positive.
func (s *Store[K, G]) QueryGenerationWindow(ctx context.Context, gen G, query vector.Vector, limit int) (Window[K], error) {
	if limit <= 0 {
		return Window[K]{}, errors.New("sqlitevec: window limit must be positive")
	}
	if limit == math.MaxInt {
		return Window[K]{}, errors.New("sqlitevec: window limit too large")
	}
	layout, queryArgs, err := s.prepareQuery(ctx, gen, query)
	if err != nil {
		return Window[K]{}, err
	}
	text := s.queryGenerationWindowSQL(layout)
	rows, err := s.db.QueryContext(ctx, text, append(queryArgs, limit+1, layout.ordinal, limit)...)
	if err != nil {
		return Window[K]{}, fmt.Errorf("query generation window: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out Window[K]
	for rows.Next() {
		var doc sql.Null[K]
		var chunk sql.Null[int]
		var revision any
		var distance sql.NullFloat64
		var rank int
		if err := rows.Scan(&doc, &chunk, &revision, &distance, &rank); err != nil {
			return Window[K]{}, fmt.Errorf("scan generation window: %w", err)
		}
		if !distance.Valid {
			return Window[K]{}, fmt.Errorf("sqlitevec: %w", vector.ErrNonFinite)
		}
		score, err := layout.score(distance.Float64)
		if err != nil {
			return Window[K]{}, err
		}
		slot := RawSlot[K]{Score: score}
		if doc.Valid {
			slot.Hit = &vector.Hit[K]{Doc: doc.V, ChunkIndex: chunk.V, Revision: revision, Score: score}
		}
		out.Raw = append(out.Raw, slot)
		if rank == limit {
			out.ProbeScore, out.HasProbe = score, true
		} else if slot.Hit != nil {
			out.Hits = append(out.Hits, *slot.Hit)
		}
	}
	if err := rows.Err(); err != nil {
		return Window[K]{}, fmt.Errorf("read generation window: %w", err)
	}
	return out, nil
}

func (s *Store[K, G]) queryGenerationWindowSQL(layout generationLayout) string {
	return s.candidateCTEs(layout, "", "", true) + `
SELECT candidates.doc_key, candidates.chunk_index, candidates.revision, ranked.distance, ranked.raw_rank
FROM ranked LEFT JOIN candidates ON candidates.vec_rowid = ranked.rowid
ORDER BY ranked.raw_rank`
}

// prepareQuery looks up gen and returns the query-vector arguments its
// candidate statements bind first.
func (s *Store[K, G]) prepareQuery(ctx context.Context, gen G, query vector.Vector) (generationLayout, []any, error) {
	layout, err := s.lookupGeneration(ctx, gen)
	if err != nil {
		return generationLayout{}, nil, err
	}
	if len(query) != layout.dimension {
		return generationLayout{}, nil, fmt.Errorf("query has %d dimensions, generation expects %d", len(query), layout.dimension)
	}
	return layout, layout.distanceArgs(query), nil
}

// candidateCTEs is shared by ordinary, composable and probed searches. Keep
// KNN materialized and on the outer side of the chunk-map join (see the plan
// regression test). A probe ranks the raw window before any source joins.
// Cosine and L2 generations use vec0 MATCH. vec0 cannot rank by inner
// product, so an inner-product generation scores every row via sqlite-vec's
// float32 cosine and L2 distances (see distanceSelect).
func (s *Store[K, G]) candidateCTEs(layout generationLayout, projection, predicate string, probe bool) string {
	ordinal := layout.ordinal
	knn := fmt.Sprintf(`SELECT rowid, distance FROM %s WHERE embedding MATCH vec_f32(?) ORDER BY distance LIMIT ?`, s.vecTable(ordinal))
	if layout.metric == vector.MetricInnerProduct {
		knn = layout.distanceSelect("rowid", "embedding", "FROM "+s.vecTable(ordinal)) + " ORDER BY distance, rowid LIMIT ?"
	}
	text := fmt.Sprintf(`WITH knn AS MATERIALIZED (
    %s
)`, knn)
	from := "knn"
	if probe {
		text += `, ranked AS MATERIALIZED (
    SELECT rowid, distance, row_number() OVER (ORDER BY distance, rowid) - 1 AS raw_rank FROM knn
)`
		from = "ranked knn"
	}
	text += fmt.Sprintf(`, candidates AS (
    SELECT c.doc_key, c.chunk_index, stamp.revision, knn.distance, knn.rowid AS vec_rowid%s
      FROM %s CROSS JOIN %s c ON c.ordinal = ? AND c.vec_rowid = knn.rowid
      JOIN %s d ON d.%s = c.doc_key
      LEFT JOIN %s stamp ON stamp.ordinal = c.ordinal AND stamp.doc_key = c.doc_key
     WHERE %s`, projection, from, s.chunksTable(), s.schema.DocsTable, s.schema.IDColumn, s.stampsTable(), s.coveredPredicate("d", "stamp"))
	if probe {
		text += " AND knn.raw_rank <= ?"
	}
	if predicate != "" {
		text += " AND (" + predicate + ")"
	}
	return text + ")"
}

// lookupGenerationOn reads gen's layout through a caller's handle, which may
// be a transaction the store does not own.
func (s *Store[K, G]) lookupGenerationOn(ctx context.Context, db sqlquery.Queryer, gen G) (generationLayout, error) {
	if db == nil {
		return generationLayout{}, errors.New("sqlitevec: query handle is required")
	}
	var layout generationLayout
	err := s.readWithMetric(ctx, db, func(metric string) error {
		rows, err := db.QueryContext(ctx, fmt.Sprintf(
			`SELECT ordinal, dimension, %s FROM %s WHERE gen_key = ?`, metric, s.generationsTable()), gen)
		if err != nil {
			return fmt.Errorf("sqlitevec: lookup generation %v: %w", gen, err)
		}
		defer func() { _ = rows.Close() }()
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return fmt.Errorf("sqlitevec: lookup generation %v: %w", gen, err)
			}
			return fmt.Errorf("generation %v: %w", gen, ErrGenerationNotFound)
		}
		layout, err = s.scanGeneration(rows, gen)
		return err
	})
	return layout, err
}
