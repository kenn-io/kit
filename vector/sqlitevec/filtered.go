package sqlitevec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"go.kenn.io/kit/search/sqlquery"
	"go.kenn.io/kit/vector"
)

// FilteredQuery describes an exact search over current, eligible source rows.
type FilteredQuery struct {
	// ResultLimit is a positive bound on returned chunks, or groups when
	// GroupColumn is set. It is applied after freshness, source filtering,
	// and grouping. There is no global nearest-neighbor candidate window.
	ResultLimit int
	// SourcePredicate filters the source table aliased as d. SQL is trusted;
	// user values belong in Args. The predicate runs before distance ranking.
	SourcePredicate sqlquery.Predicate
	// GroupColumn optionally names one source column whose equal values form
	// a group. The closest chunk represents each group, retaining its document
	// and chunk identity. NULL values form one group, as in SQL GROUP BY.
	GroupColumn string
	// Documents, when non-empty, limits the search to these document keys.
	// The query looks their chunks up by key instead of reading every chunk
	// of the generation, so its cost follows the listed documents. Keys must
	// encode as JSON strings or numbers. SourcePredicate still applies.
	Documents []any
}

// BuildFilteredQuery returns doc_key, chunk_index, revision, and distance in
// ascending distance order for the generation's metric (see
// vector.Metric.ScoreFromDistance), breaking ties by document key and chunk
// index. Filtering and optional grouping precede ResultLimit, so ineligible
// documents and long groups cannot consume the result window.
//
// This exact query computes distances for all eligible, current chunks. Its
// cost grows with that set rather than ResultLimit. Execute with a bounded
// context. Use BuildCandidateQuery when a bounded raw KNN window is desired.
//
// Generation lookup and execution use the caller's handle, which can be one
// transaction. Execute the returned query on the same handle. When its context
// can be canceled, that handle must be a transaction or a *sql.Conn: canceling
// the first vector lookup on another pooled connection can crash sqlite-vec.
// Outer queries must specify their own ordering and preserve argument order.
func (s *Store[K, G]) BuildFilteredQuery(ctx context.Context, db sqlquery.Queryer, gen G, query vector.Vector, q FilteredQuery) (sqlquery.Query, error) {
	if q.ResultLimit <= 0 {
		return sqlquery.Query{}, errors.New("sqlitevec: filtered result limit must be positive")
	}
	if q.GroupColumn != "" && !identifierPattern.MatchString(q.GroupColumn) {
		return sqlquery.Query{}, errors.New("sqlitevec: invalid group column")
	}
	predicate := strings.TrimSpace(q.SourcePredicate.SQL)
	if predicate == "" && len(q.SourcePredicate.Args) != 0 {
		return sqlquery.Query{}, errors.New("sqlitevec: source predicate arguments require SQL")
	}
	layout, err := s.lookupGenerationOn(ctx, db, gen)
	if err != nil {
		return sqlquery.Query{}, err
	}
	if len(query) != layout.dimension {
		return sqlquery.Query{}, fmt.Errorf("query has %d dimensions, generation expects %d", len(query), layout.dimension)
	}
	if err := s.warmRowLookup(ctx, db, layout.ordinal); err != nil {
		return sqlquery.Query{}, err
	}
	ordinal := layout.ordinal
	group := ""
	if q.GroupColumn != "" {
		group = fmt.Sprintf(`, d."%s" AS group_key`, q.GroupColumn)
	}
	source := s.chunksTable() + " c"
	var args []any
	if len(q.Documents) > 0 {
		// Normalize float32 keys (including named types) to float64 so JSON
		// matches SQLite's bound float64 value.
		normalized := make([]any, len(q.Documents))
		for i, doc := range q.Documents {
			if rv := reflect.ValueOf(doc); rv.IsValid() && rv.Kind() == reflect.Float32 {
				normalized[i] = rv.Float()
			} else {
				normalized[i] = doc
			}
		}
		keys, err := json.Marshal(normalized)
		if err != nil {
			return sqlquery.Query{}, fmt.Errorf("sqlitevec: encode documents: %w", err)
		}
		// Driving the join from the listed keys lets SQLite probe the
		// numeric doc-key index instead of scanning the generation's chunks.
		source = fmt.Sprintf(`(SELECT DISTINCT value FROM json_each(?)) k
      CROSS JOIN %s c ON c.ordinal = ? AND %s = %s AND c.doc_key = k.value`,
			s.chunksTable(), numericDocKey("c.doc_key"), numericDocKey("k.value"))
		args = append(args, string(keys), ordinal)
	}
	text := fmt.Sprintf(`WITH eligible AS MATERIALIZED (
    SELECT c.doc_key, c.chunk_index, stamp.revision, c.vec_rowid%s
      FROM %s
      JOIN %s d ON d.%s = c.doc_key
      LEFT JOIN %s stamp ON stamp.ordinal = c.ordinal AND stamp.doc_key = c.doc_key
     WHERE c.ordinal = ? AND %s`, group, source, s.schema.DocsTable,
		s.schema.IDColumn, s.stampsTable(), s.coveredPredicate("d", "stamp"))
	args = append(args, ordinal)
	if predicate != "" {
		text += " AND (" + predicate + ")"
		args = append(args, q.SourcePredicate.Args...)
	}
	text += `
), scored AS MATERIALIZED (
    ` + layout.distanceSelect("e.*", "v.embedding", "FROM eligible e CROSS JOIN "+s.vecTable(ordinal)+" v ON v.rowid = e.vec_rowid") + `
)`
	args = append(args, layout.distanceArgs(query)...)
	from := "scored"
	if q.GroupColumn != "" {
		text += `, ranked AS (
    SELECT *, row_number() OVER (PARTITION BY group_key ORDER BY distance, doc_key, chunk_index) AS group_rank
      FROM scored
)`
		from = "ranked WHERE group_rank = 1"
	}
	text += " SELECT doc_key, chunk_index, revision, distance FROM " + from + " ORDER BY distance, doc_key, chunk_index LIMIT ?"
	args = append(args, q.ResultLimit)
	return sqlquery.Query{SQL: text, Args: args}, nil
}
