package sqlitevec

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"

	"go.kenn.io/kit/vector"
)

// PendingForGeneration scans the caller's documents table for rows whose
// stamp does not yet match gen, ordered by primary key for stable paging.
// When the schema names a revision column, each row's revision is returned
// so SaveVectors can stamp optimistically.
func (s *Store[K, G]) PendingForGeneration(ctx context.Context, gen G, after *K, limit int) ([]vector.Pending[K], error) {
	layout, err := s.lookupGeneration(ctx, gen)
	if err != nil {
		return nil, err
	}
	ordinal := layout.ordinal
	columns := fmt.Sprintf("d.%s, d.%s", s.schema.IDColumn, s.schema.ContentColumn)
	args := []any{ordinal}
	if after != nil {
		args = append(args, *after)
	}
	args = append(args, limit)
	if s.schema.RevisionColumn != "" {
		columns = fmt.Sprintf("d.%s, d.%s, d.%s", s.schema.IDColumn, s.schema.ContentColumn, s.schema.RevisionColumn)
	}
	rows, err := s.db.QueryContext(ctx, s.pendingQuery(columns, after != nil), args...)
	if err != nil {
		return nil, fmt.Errorf("scan pending: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var pending []vector.Pending[K]
	for rows.Next() {
		var p vector.Pending[K]
		var content sql.NullString
		dest := []any{&p.Doc, &content}
		if s.schema.RevisionColumn != "" {
			dest = append(dest, &p.Revision)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scan pending row: %w", err)
		}
		p.Content = content.String
		pending = append(pending, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scan pending rows: %w", err)
	}
	return pending, nil
}

// coveredPredicate returns the SQL predicate that holds when the document
// row aliased docAlias has current coverage in the generation whose stamps
// row is LEFT JOINed as stampAlias: the document is not invalidated, the
// generation has stamped it, and (with a revision column) the stamped
// revision still matches. Every term is two-valued even across the LEFT
// JOIN, so callers may negate it directly.
//
// This is the single definition of freshness. PendingForGeneration selects
// NOT covered, QueryGeneration returns only covered hits, and docInvalidated
// checks NOT covered for the document's own newest generation — so a
// document is exactly one of pending or searchable for a generation, never
// both and never neither. Do not fork a new freshness expression.
func (s *Store[K, G]) coveredPredicate(docAlias, stampAlias string) string {
	predicate := fmt.Sprintf("%s.%s IS NOT NULL AND %s.doc_key IS NOT NULL",
		docAlias, s.schema.EmbedGenColumn, stampAlias)
	if s.schema.RevisionColumn != "" {
		predicate += fmt.Sprintf(" AND (%s.%s IS %s.revision)", docAlias, s.schema.RevisionColumn, stampAlias)
	}
	return "(" + predicate + ")"
}

func numericDocKey(key string) string {
	return fmt.Sprintf("CASE WHEN typeof(%[1]s)='text' AND CAST(%[1]s AS NUMERIC)=%[1]s THEN CAST(%[1]s AS NUMERIC) ELSE %[1]s END", key)
}

// docKeyMatch probes the expression index and retains the original comparison
// for SQLite's affinity and collation rules.
func (s *Store[K, G]) docKeyMatch(alias, docAlias string) string {
	key := alias + ".doc_key"
	id := docAlias + "." + s.schema.IDColumn
	return "(" + numericDocKey(key) + " = " + numericDocKey(id) + " AND " + key + " = " + id + ")"
}

func (s *Store[K, G]) pendingQuery(columns string, cursor bool) string {
	after := ""
	if cursor {
		after = fmt.Sprintf(" AND d.%s > ?", s.schema.IDColumn)
	}
	return fmt.Sprintf(`
SELECT %s
  FROM %s d
  LEFT JOIN %s stamp ON stamp.ordinal = ? AND %s
 WHERE NOT %s%s
 ORDER BY d.%s LIMIT ?`,
		columns, s.schema.DocsTable, s.stampsTable(), s.docKeyMatch("stamp", "d"),
		s.coveredPredicate("d", "stamp"), after, s.schema.IDColumn)
}

// SaveVectors replaces doc's chunk vectors for gen and stamps the document
// as embedded for gen, all in one transaction. When the schema names a
// revision column, the stamp is conditional on revision still matching the
// document's current value; on a mismatch nothing is persisted and the
// returned error wraps vector.ErrStale.
func (s *Store[K, G]) SaveVectors(ctx context.Context, gen G, doc K, revision any, vectors []vector.ChunkVector) error {
	return s.SaveDocuments(ctx, gen, []Document[K]{{Doc: doc, Revision: revision, Vectors: vectors}})
}

// Document is one document's chunk vectors for SaveDocuments.
type Document[K comparable] struct {
	Doc      K
	Revision any
	Vectors  []vector.ChunkVector
}

// SaveDocuments saves several documents for gen in one transaction, each
// under the same rules as SaveVectors. One commit for many documents avoids a
// durable sync per document when a caller indexes a large corpus. A stale or
// missing document fails the batch and nothing is persisted.
func (s *Store[K, G]) SaveDocuments(ctx context.Context, gen G, docs []Document[K]) error {
	if len(docs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin save vectors: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.SaveDocumentsTx(ctx, tx, gen, docs); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit save vectors: %w", err)
	}
	return nil
}

// SaveDocumentsTx saves several documents for gen inside the caller's
// transaction, so callers can combine catalog fencing with vector writes
// atomically. Roll back tx on any error.
func (s *Store[K, G]) SaveDocumentsTx(ctx context.Context, tx *sql.Tx, gen G, docs []Document[K]) error {
	if tx == nil {
		return errors.New("sqlitevec: nil transaction")
	}
	if len(docs) == 0 {
		return nil
	}
	layout, err := s.lookupGenerationTx(ctx, tx, gen)
	if err != nil {
		return err
	}
	for _, doc := range docs {
		if doc.Revision != nil && s.schema.RevisionColumn == "" {
			return fmt.Errorf("revision given for document %v but schema names no revision column", doc.Doc)
		}
		for _, cv := range doc.Vectors {
			if len(cv.Vector) != layout.dimension {
				return fmt.Errorf("chunk %d has %d dimensions, generation expects %d", cv.ChunkIndex, len(cv.Vector), layout.dimension)
			}
		}
	}
	for _, doc := range docs {
		if err := s.saveDocumentTx(ctx, tx, gen, layout.ordinal, doc.Doc, doc.Revision, doc.Vectors); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store[K, G]) saveDocumentTx(ctx context.Context, tx *sql.Tx, gen G, ordinal int64, doc K, revision any, vectors []vector.ChunkVector) error {
	invalidated, err := s.docInvalidated(ctx, tx, doc)
	if err != nil {
		return err
	}
	if invalidated {
		if err := s.deleteDocumentVectors(ctx, tx, doc); err != nil {
			return err
		}
	} else if err := s.deleteGenerationVectors(ctx, tx, ordinal, doc); err != nil {
		return err
	}

	for _, cv := range vectors {
		expr, value, err := vectorValue(cv.Vector)
		if err != nil {
			return fmt.Errorf("serialize vector: %w", err)
		}
		res, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s (embedding) VALUES (%s)`, s.vecTable(ordinal), expr), value)
		if err != nil {
			return fmt.Errorf("insert vector: %w", err)
		}
		rowid, err := res.LastInsertId()
		if err != nil {
			return fmt.Errorf("vector rowid: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`INSERT INTO %s (ordinal, doc_key, chunk_index, vec_rowid) VALUES (?, ?, ?, ?)`, s.chunksTable()),
			ordinal, doc, cv.ChunkIndex, rowid); err != nil {
			return fmt.Errorf("insert chunk map: %w", err)
		}
	}

	var res sql.Result
	if s.schema.RevisionColumn != "" {
		// IS rather than = so a NULL revision still matches NULL.
		res, err = tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE %s SET %s = ? WHERE %s = ? AND %s IS ?`,
				s.schema.DocsTable, s.schema.EmbedGenColumn, s.schema.IDColumn, s.schema.RevisionColumn),
			gen, doc, revision)
	} else {
		res, err = tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE %s SET %s = ? WHERE %s = ?`, s.schema.DocsTable, s.schema.EmbedGenColumn, s.schema.IDColumn),
			gen, doc)
	}
	if err != nil {
		return fmt.Errorf("stamp embed generation: %w", err)
	}
	stamped, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("stamp embed generation rows: %w", err)
	}
	if stamped == 0 {
		if s.schema.RevisionColumn != "" {
			exists, err := s.docExists(ctx, tx, doc)
			if err != nil {
				return err
			}
			if exists {
				// The document changed between scan and save. Roll back so
				// the stale vectors are not stamped over the newer content;
				// the document stays pending and is re-read next run.
				return fmt.Errorf("document %v: %w", doc, vector.ErrStale)
			}
		}
		// The source row vanished between scan and save (or the key is
		// wrong). Roll back rather than commit vectors with no document,
		// which QueryGeneration would otherwise surface as orphan hits.
		return fmt.Errorf("document %v not present in %s; vectors not persisted", doc, s.schema.DocsTable)
	}
	stampRevision := revision
	if s.schema.RevisionColumn != "" {
		if err := tx.QueryRowContext(ctx,
			fmt.Sprintf(`SELECT %s FROM %s WHERE %s = ?`, s.schema.RevisionColumn, s.schema.DocsTable, s.schema.IDColumn),
			doc).Scan(&stampRevision); err != nil {
			return fmt.Errorf("read stamped revision: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE %s SET revision = ? WHERE doc_key = ? AND revision IS ?`, s.stampsTable()),
			stampRevision, doc, revision); err != nil {
			return fmt.Errorf("advance revision stamps: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf(`INSERT INTO %s (ordinal, doc_key, revision) VALUES (?, ?, ?)
ON CONFLICT(ordinal, doc_key) DO UPDATE SET revision = excluded.revision`, s.stampsTable()),
		ordinal, doc, stampRevision); err != nil {
		return fmt.Errorf("stamp revision: %w", err)
	}
	return nil
}

// DeleteVectors removes doc's vectors and chunk mappings from every
// generation. Callers invoke it when deleting a source document; without
// it the orphaned vectors keep occupying KNN result slots even though
// QueryGeneration filters them out of hits.
func (s *Store[K, G]) DeleteVectors(ctx context.Context, doc K) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete vectors: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.DeleteVectorsTx(ctx, tx, doc); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete vectors: %w", err)
	}
	return nil
}

// DeleteVectorsTx removes doc's vectors and chunk mappings from every
// generation inside the caller's transaction, so callers can combine catalog
// fencing and source-row deletion with vector cleanup atomically.
func (s *Store[K, G]) DeleteVectorsTx(ctx context.Context, tx *sql.Tx, doc K) error {
	if tx == nil {
		return errors.New("sqlitevec: nil transaction")
	}
	return s.deleteDocumentVectors(ctx, tx, doc)
}

func (s *Store[K, G]) docInvalidated(ctx context.Context, tx *sql.Tx, doc K) (bool, error) {
	query := fmt.Sprintf(`
SELECT CASE WHEN %s THEN 0 ELSE 1 END
  FROM %s d
  LEFT JOIN %s gen ON gen.gen_key = d.%s
  LEFT JOIN %s stamp ON stamp.ordinal = gen.ordinal AND %s
 WHERE d.%s = ?`,
		s.coveredPredicate("d", "stamp"),
		s.schema.DocsTable, s.generationsTable(), s.schema.EmbedGenColumn,
		s.stampsTable(), s.docKeyMatch("stamp", "d"), s.schema.IDColumn)
	var invalidated int
	err := tx.QueryRowContext(ctx, query, doc).Scan(&invalidated)
	if err == sql.ErrNoRows {
		return false, fmt.Errorf("document %v not present in %s; vectors not persisted", doc, s.schema.DocsTable)
	}
	if err != nil {
		return false, fmt.Errorf("read embed generation: %w", err)
	}
	return invalidated != 0, nil
}

func (s *Store[K, G]) deleteGenerationVectors(ctx context.Context, tx *sql.Tx, ordinal int64, doc K) error {
	rowids, err := s.docRowids(ctx, tx, ordinal, doc)
	if err != nil {
		return err
	}
	for _, rowid := range rowids {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE rowid = ?`, s.vecTable(ordinal)), rowid); err != nil {
			return fmt.Errorf("delete stale vector: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE ordinal = ? AND doc_key = ?`, s.chunksTable()), ordinal, doc); err != nil {
		return fmt.Errorf("delete stale chunk map: %w", err)
	}
	return nil
}

func (s *Store[K, G]) deleteDocumentVectors(ctx context.Context, tx *sql.Tx, doc K) error {
	rows, err := tx.QueryContext(ctx,
		fmt.Sprintf(`SELECT ordinal, vec_rowid FROM %s WHERE doc_key = ?`, s.chunksTable()), doc)
	if err != nil {
		return fmt.Errorf("read chunk map: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type chunkRef struct{ ordinal, rowid int64 }
	var refs []chunkRef
	for rows.Next() {
		var ref chunkRef
		if err := rows.Scan(&ref.ordinal, &ref.rowid); err != nil {
			return fmt.Errorf("scan chunk rowid: %w", err)
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read chunk map: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("read chunk map: %w", err)
	}

	for _, ref := range refs {
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`DELETE FROM %s WHERE rowid = ?`, s.vecTable(ref.ordinal)), ref.rowid); err != nil {
			return fmt.Errorf("delete vector: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM %s WHERE doc_key = ?`, s.chunksTable()), doc); err != nil {
		return fmt.Errorf("delete chunk map: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM %s WHERE doc_key = ?`, s.stampsTable()), doc); err != nil {
		return fmt.Errorf("delete revision stamps: %w", err)
	}
	return nil
}

func (s *Store[K, G]) docExists(ctx context.Context, tx *sql.Tx, doc K) (bool, error) {
	var one int
	err := tx.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT 1 FROM %s WHERE %s = ?`, s.schema.DocsTable, s.schema.IDColumn), doc).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check document %v: %w", doc, err)
	}
	return true, nil
}

func (s *Store[K, G]) docRowids(ctx context.Context, tx txQuerier, ordinal int64, doc K) ([]int64, error) {
	rows, err := tx.QueryContext(ctx,
		fmt.Sprintf(`SELECT vec_rowid FROM %s WHERE ordinal = ? AND doc_key = ?`, s.chunksTable()), ordinal, doc)
	if err != nil {
		return nil, fmt.Errorf("read chunk map: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var rowids []int64
	for rows.Next() {
		var rowid int64
		if err := rows.Scan(&rowid); err != nil {
			return nil, fmt.Errorf("scan chunk rowid: %w", err)
		}
		rowids = append(rowids, rowid)
	}
	return rowids, rows.Err()
}

// LiveGenerations returns building and active generations, building first,
// so Merge prefers the newer generation when a document is in both.
func (s *Store[K, G]) LiveGenerations(ctx context.Context) ([]G, error) {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
SELECT gen_key FROM %s
 WHERE state IN (?, ?)
 ORDER BY CASE state WHEN ? THEN 0 ELSE 1 END, ordinal`, s.generationsTable()),
		string(StateBuilding), string(StateActive), string(StateBuilding))
	if err != nil {
		return nil, fmt.Errorf("list live generations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var gens []G
	for rows.Next() {
		var gen G
		if err := rows.Scan(&gen); err != nil {
			return nil, fmt.Errorf("scan generation key: %w", err)
		}
		gens = append(gens, gen)
	}
	return gens, rows.Err()
}

// QueryGeneration runs a nearest-neighbor search within gen's vec0 table
// under gen's metric and maps each neighbor back to its document and chunk.
// Score follows vector.Metric.ScoreFromDistance so higher is more similar.
// limit must be positive.
//
// A hit is returned only when its source row still exists and gen's
// coverage of that row is current — the same coveredPredicate that drives
// PendingForGeneration — so deleted rows and stale vectors for edited or
// invalidated documents never surface, even before the next fill replaces
// them. Freshness is per generation via the stamps table; the filter never
// compares the embed-gen column to gen, which records only the newest
// generation and would wrongly hide valid hits while generations overlap.
// Filtered vectors still occupy KNN slots inside limit until SaveVectors
// or DeleteVectors removes them.
// queryGenerationSQL builds QueryGeneration's statement: the KNN runs
// against the vec0 table alone (its required form), then joins to the chunk
// map to recover document keys and to the source and stamps tables to keep
// only covered documents. The statement binds the generation's query-vector
// arguments, then limit and ordinal.
//
// MATERIALIZED and CROSS JOIN are load-bearing, not style. Without them
// SQLite is free to plan the CTE as a co-routine on the inner side of the
// join, re-running the entire brute-force vec0 scan once per chunk-map row —
// observed as a >9-minute query over a 116k x 2560-dim generation whose
// single scan takes ~300ms. MATERIALIZED forces one evaluation of the KNN,
// and CROSS JOIN pins knn as the outermost loop so the chunk map is probed
// by its (ordinal, vec_rowid) index limit times, never the reverse.
func (s *Store[K, G]) queryGenerationSQL(layout generationLayout, scanned bool) string {
	return s.candidateCTEs(layout, "", "", false, scanned) +
		" SELECT doc_key, chunk_index, distance, revision FROM candidates ORDER BY distance, vec_rowid"
}

func (s *Store[K, G]) QueryGeneration(ctx context.Context, gen G, query vector.Vector, limit int) ([]vector.Hit[K], error) {
	if limit <= 0 {
		return nil, errors.New("sqlitevec: query limit must be positive")
	}
	layout, queryArgs, scanned, err := s.prepareQuery(ctx, gen, query, limit)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, s.queryGenerationSQL(layout, scanned), append(queryArgs, limit, layout.ordinal)...)
	if err != nil {
		return nil, fmt.Errorf("query generation: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var hits []vector.Hit[K]
	for rows.Next() {
		var (
			doc        K
			chunkIndex int
			distance   sql.NullFloat64
			revision   any
		)
		if err := rows.Scan(&doc, &chunkIndex, &distance, &revision); err != nil {
			return nil, fmt.Errorf("scan hit: %w", err)
		}
		if !distance.Valid {
			return nil, fmt.Errorf("sqlitevec: %w", vector.ErrNonFinite)
		}
		score, err := layout.score(distance.Float64)
		if err != nil {
			return nil, err
		}
		hits = append(hits, vector.Hit[K]{Doc: doc, ChunkIndex: chunkIndex, Revision: revision, Score: score})
	}
	return hits, rows.Err()
}

// ScoreFromDistance turns a raw cosine distance into the similarity stored
// on a hit. Generations with another metric convert with
// vector.Metric.ScoreFromDistance. A NaN or infinite distance makes the score non-finite, which is
// an error and is not stored.
func ScoreFromDistance(distance float64) (float32, error) {
	return scoreFromDistance(distance)
}

func scoreFromDistance(distance float64) (float32, error) {
	return generationLayout{metric: vector.MetricCosine}.score(distance)
}

// score converts a distance column to Hit.Score for the generation's metric.
func (layout generationLayout) score(distance float64) (float32, error) {
	score, err := layout.metric.ScoreFromDistance(distance)
	if err != nil {
		return 0, fmt.Errorf("sqlitevec: %w", err)
	}
	return score, nil
}

// distanceArgs binds query for distanceSelect. Inner product binds the
// query's length twice, then the query and a zero vector of its dimension.
func (layout generationLayout) distanceArgs(query vector.Vector) []any {
	_, value, _ := vectorValue(query)
	if layout.metric != vector.MetricInnerProduct {
		return []any{value}
	}
	var squared float64
	for _, component := range query {
		squared += float64(component) * float64(component)
	}
	length := math.Sqrt(squared)
	_, zero, _ := vectorValue(make([]float32, len(query)))
	return []any{length, length, value, zero}
}

// distanceSelect selects columns plus distance, the ranking distance between
// column and the query bound by distanceArgs: the cosine or Euclidean
// distance, or the negated inner product. from is the statement's FROM
// clause.
//
// sqlite-vec has no inner-product function, but its cosine distance divides
// a direct float32 dot product by both lengths. Inner product multiplies the
// lengths back: a.q = |a| |q| (1 - cosine distance), where |a| is a's
// Euclidean distance from the zero vector. sqlite-vec returns the cosine
// distance as a float32, so the result is accurate to about 1e-7 of |a| |q|,
// the precision a cosine generation ranks with. A zero vector has no cosine
// distance and scores 0. Do not derive the inner product from Euclidean
// distances instead: (|a-q|^2 - |a+q|^2) / 4 subtracts two rounded values of
// about |a|^2, which loses whole units once a vector is 10,000 long.
func (layout generationLayout) distanceSelect(columns, column, from string) string {
	switch layout.metric {
	case vector.MetricInnerProduct:
		return fmt.Sprintf(`SELECT m.*, CASE WHEN m.length = 0 OR ? = 0 THEN 0.0 ELSE m.length * ? * (m.cosine - 1.0) END AS distance FROM (
        SELECT %s, vec_distance_cosine(%s, vec_f32(?)) AS cosine, vec_distance_l2(%s, vec_f32(?)) AS length %s) m`,
			columns, column, column, from)
	case vector.MetricL2:
		return fmt.Sprintf("SELECT %s, vec_distance_l2(%s, vec_f32(?)) AS distance %s", columns, column, from)
	default:
		return fmt.Sprintf("SELECT %s, vec_distance_cosine(%s, vec_f32(?)) AS distance %s", columns, column, from)
	}
}

// txQuerier is the read surface shared by *sql.DB and *sql.Tx.
type txQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}
