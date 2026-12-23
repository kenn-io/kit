package pgvector

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/kit/search/postgres"
	"go.kenn.io/kit/search/sqlquery"
	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/internal/vectorliteral"
)

// ErrVectorRange reports an L2 or inner-product vector component whose
// magnitude exceeds half-precision float16 range (65504).
var ErrVectorRange = errors.New("pgvector: vector component exceeds half precision")

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// PendingForGeneration returns uncovered documents in key order.
func (s *Store[K, G]) PendingForGeneration(ctx context.Context, gen G, after *K, limit int) ([]vector.Pending[K], error) {
	row, err := s.lookup(ctx, s.db, gen, false)
	if err != nil {
		return nil, err
	}
	if row.state == vector.StateRetired {
		return nil, vector.ErrRetired
	}
	args := []any{row.id}
	cursor := ""
	if after != nil {
		args = append(args, *after)
		cursor = " AND d." + postgres.QuoteIdentifier(s.schema.IDColumn) + " > $2"
	}
	args = append(args, limit)
	q := fmt.Sprintf(`SELECT d.%s,d.%s,d.%s FROM %s d LEFT JOIN %s stamp ON stamp.generation_id=$1 AND stamp.doc_key=d.%s WHERE NOT %s%s ORDER BY d.%s LIMIT $%d`, postgres.QuoteIdentifier(s.schema.IDColumn), postgres.QuoteIdentifier(s.schema.ContentColumn), postgres.QuoteIdentifier(s.schema.RevisionColumn), postgres.QuoteIdentifier(s.schema.DocsTable), s.stamps(), postgres.QuoteIdentifier(s.schema.IDColumn), s.covered("d", "stamp"), cursor, postgres.QuoteIdentifier(s.schema.IDColumn), len(args))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []vector.Pending[K]
	for rows.Next() {
		var p vector.Pending[K]
		var content sql.NullString
		if err := rows.Scan(&p.Doc, &content, &p.Revision); err != nil {
			return nil, err
		}
		p.Content = content.String
		out = append(out, p)
	}
	return out, rows.Err()
}

// metricOps maps a metric to its pgvector distance operator, HNSW operator
// class, and the expression that turns the operator's result into
// Hit.Score. <#> returns the negated inner product.
var metricOps = map[vector.Metric]struct{ operator, opclass, score string }{
	vector.MetricCosine:       {operator: "<=>", opclass: "halfvec_cosine_ops", score: "1-(%s)"},
	vector.MetricL2:           {operator: "<->", opclass: "halfvec_l2_ops", score: "-(%s)"},
	vector.MetricInnerProduct: {operator: "<#>", opclass: "halfvec_ip_ops", score: "-(%s)"},
}

// maxHalfvec is the largest finite half-precision magnitude.
const maxHalfvec = 65504

// halfvecFor formats v for a generation's metric. Cosine scales v (see
// halfvec). L2 and inner-product distances depend on magnitude, so their
// components are stored as given and must fit half precision.
func halfvecFor(metric vector.Metric, v vector.Vector) (string, error) {
	if metric == vector.MetricCosine {
		return halfvec(v)
	}
	for i, component := range v {
		value := float64(component)
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return "", fmt.Errorf("pgvector: vector component %d is non-finite", i)
		}
		if math.Abs(value) > maxHalfvec {
			return "", fmt.Errorf("%w: component %d", ErrVectorRange, i)
		}
	}
	return vectorliteral.Format(v), nil
}

// halfvec preserves cosine direction by scaling the largest component to one.
// Scaling in float64 handles the full range of finite float32 inputs.
func halfvec(v vector.Vector) (string, error) {
	var maxComponent float64
	for i, component := range v {
		value := float64(component)
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return "", fmt.Errorf("pgvector: vector component %d is non-finite", i)
		}
		maxComponent = max(maxComponent, math.Abs(value))
	}
	if maxComponent == 0 {
		return "", errors.New("pgvector: vector has zero norm")
	}
	scaled := make([]float32, len(v))
	for i, component := range v {
		scaled[i] = float32(float64(component) / maxComponent)
	}
	return vectorliteral.Format(scaled), nil
}

// SaveVectors atomically checks the document revision, replaces chunks, and stamps it.
func (s *Store[K, G]) SaveVectors(ctx context.Context, gen G, doc K, revision any, vectors []vector.ChunkVector) error {
	tx, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	row, err := s.lookup(ctx, tx, gen, true)
	if err != nil {
		return err
	}
	if row.state == vector.StateRetired {
		return vector.ErrRetired
	}
	if err = s.saveDocument(ctx, tx, row, doc, revision, vectors); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store[K, G]) saveDocument(ctx context.Context, tx *sql.Tx, row generationRow, doc K, revision any, vectors []vector.ChunkVector) error {
	var err error
	id := row.id
	halfvecs := make([]string, len(vectors))
	indexes := make([]int64, len(vectors))
	for i, cv := range vectors {
		if len(cv.Vector) != row.dim {
			return fmt.Errorf("chunk %d has %d dimensions, expected %d", cv.ChunkIndex, len(cv.Vector), row.dim)
		}
		halfvecs[i], err = halfvecFor(row.metric, cv.Vector)
		if err != nil {
			return fmt.Errorf("chunk %d: %w", cv.ChunkIndex, err)
		}
		indexes[i] = int64(cv.ChunkIndex)
	}
	var matches bool
	err = tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT %s IS NOT DISTINCT FROM $2 FROM %s WHERE %s=$1 FOR NO KEY UPDATE`, postgres.QuoteIdentifier(s.schema.RevisionColumn), postgres.QuoteIdentifier(s.schema.DocsTable), postgres.QuoteIdentifier(s.schema.IDColumn)), doc, revision).Scan(&matches)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("document %v missing: %w", doc, vector.ErrStale)
	}
	if err != nil {
		return err
	}
	if !matches {
		return vector.ErrStale
	}
	deleteQuery := fmt.Sprintf(`DELETE FROM %s WHERE doc_key=$1`, s.chunkTable(id))
	deleteArgs := []any{doc}
	if s.schema.SharedChunks {
		deleteQuery += " AND generation_id=$2"
		deleteArgs = append(deleteArgs, id)
	}
	if _, err = tx.ExecContext(ctx, deleteQuery, deleteArgs...); err != nil {
		return err
	}
	if len(vectors) > 0 {
		cols, vals, args := "doc_key", "$1", []any{doc, indexes, halfvecs}
		if s.schema.SharedChunks {
			cols, vals, args = "generation_id,doc_key", "$4,$1", append(args, id)
		}
		if _, err = tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s (%s,chunk_index,embedding) SELECT %s,chunk_index,embedding::%s.halfvec FROM unnest($2::bigint[],$3::text[]) AS chunks(chunk_index,embedding)`, s.chunkTable(id), cols, vals, postgres.QuoteIdentifier(s.ext)), args...); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s (generation_id,doc_key,revision) SELECT $1,%s,%s FROM %s WHERE %s=$2 ON CONFLICT (generation_id,doc_key) DO UPDATE SET revision=excluded.revision`, s.stamps(), postgres.QuoteIdentifier(s.schema.IDColumn), postgres.QuoteIdentifier(s.schema.RevisionColumn), postgres.QuoteIdentifier(s.schema.DocsTable), postgres.QuoteIdentifier(s.schema.IDColumn)), id, doc)
	return err
}

// LiveGenerations returns building generations before active generations, newest first.
func (s *Store[K, G]) LiveGenerations(ctx context.Context) ([]G, error) {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`SELECT gen_key,state FROM %s WHERE state IN ($1,$2) OR state NOT IN ($3,$1,$2,$4) ORDER BY CASE WHEN state=$1 THEN 0 WHEN state=$2 THEN 1 ELSE 2 END,id DESC`, s.generations()), vector.StateBuilding, vector.StateActive, vector.StatePending, vector.StateRetired)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var gens []G
	for rows.Next() {
		var gen G
		var state vector.State
		if err := rows.Scan(&gen, &state); err != nil {
			return nil, err
		}
		if !knownState(state) {
			return nil, fmt.Errorf("generation %v has unknown generation state %q", gen, state)
		}
		if state == vector.StateBuilding || state == vector.StateActive {
			gens = append(gens, gen)
		}
	}
	return gens, rows.Err()
}

// QueryGeneration returns current chunk hits ordered by the generation's metric. Stale
// chunks are filtered while the index is scanned, so they do not take result slots.
func (s *Store[K, G]) QueryGeneration(ctx context.Context, gen G, query vector.Vector, limit int) ([]vector.Hit[K], error) {
	return s.QueryGenerationWithPredicate(ctx, gen, query, limit, sqlquery.Predicate{})
}

// QueryGenerationWithPredicate applies a trusted source filter before the
// candidate limit. When a predicate is set and the vector index stops scanning
// before it finds enough matches, the search runs again without the index, so a
// short result means that no other current document matches. The predicate refers to the documents table as d and uses
// anonymous ? placeholders.
func (s *Store[K, G]) QueryGenerationWithPredicate(ctx context.Context, gen G, query vector.Vector, limit int, predicate sqlquery.Predicate) ([]vector.Hit[K], error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	hits, reclaimed, err := s.queryGenerationWithPredicateTx(ctx, tx, gen, query, limit, predicate, false)
	if err != nil || reclaimed {
		return hits, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return hits, nil
}

// QueryGenerationWithPredicateTx runs QueryGenerationWithPredicate inside the
// caller's read transaction so catalog lookups and vector search share one
// snapshot. The caller owns committing or rolling back tx.
//
// In default per-generation storage, this acquires ACCESS SHARE on the
// generation's chunk table (held until tx ends, which blocks concurrent Reclaim
// until tx completes). Indexed generations temporarily adjust and restore
// tx's HNSW settings.
// Under REPEATABLE READ, if another session retires and reclaims gen after tx's
// snapshot started, the storage lock fails because the chunk table is gone;
// retry in a fresh transaction.
func (s *Store[K, G]) QueryGenerationWithPredicateTx(ctx context.Context, tx *sql.Tx, gen G, query vector.Vector, limit int, predicate sqlquery.Predicate) ([]vector.Hit[K], error) {
	if tx == nil {
		return nil, errors.New("pgvector: nil transaction")
	}
	hits, _, err := s.queryGenerationWithPredicateTx(ctx, tx, gen, query, limit, predicate, true)
	return hits, err
}

func (s *Store[K, G]) queryGenerationWithPredicateTx(ctx context.Context, tx *sql.Tx, gen G, query vector.Vector, limit int, predicate sqlquery.Predicate, callerTx bool) (_ []vector.Hit[K], _ bool, resultErr error) {
	row, err := s.lookup(ctx, tx, gen, false)
	if err != nil {
		return nil, false, err
	}
	if len(query) != row.dim {
		return nil, false, fmt.Errorf("query has %d dimensions, expected %d", len(query), row.dim)
	}
	sqlText, args, err := s.candidateQuery(row, query, limit, predicate, false)
	if err != nil {
		return nil, false, err
	}
	if !s.schema.SharedChunks {
		reclaimed, err := s.lockChunks(ctx, tx, gen, row, callerTx)
		if err != nil {
			return nil, false, fmt.Errorf("lock generation storage: %w", err)
		}
		if reclaimed {
			return nil, true, nil
		}
	}
	indexed := !s.schema.SharedChunks && row.dim <= maxHNSWDimensions
	if indexed {
		if callerTx {
			queryLiteral, _ := args[0].(string)
			previousEF, previousIterative, err := readHNSWSettings(ctx, tx, postgres.QuoteIdentifier(s.ext), queryLiteral)
			if err != nil {
				return nil, false, err
			}
			defer func() { resultErr = restoreHNSW(ctx, tx, resultErr, previousEF, previousIterative) }()
		}
		if _, err = tx.ExecContext(ctx, fmt.Sprintf(`SET LOCAL hnsw.ef_search = %d`, min(max(limit, 40), 1000))); err != nil {
			return nil, false, err
		}
		if _, err = tx.ExecContext(ctx, `SET LOCAL hnsw.iterative_scan = strict_order`); err != nil {
			return nil, false, err
		}
	}
	hits, err := queryHits[K](ctx, tx, sqlText, args)
	if err != nil {
		return nil, false, err
	}
	if indexed && len(hits) < limit && strings.TrimSpace(predicate.SQL) != "" {
		// pgvector stops at its scan and memory limits even when the filter has
		// removed every candidate so far.
		sqlText, args, err = s.candidateQuery(row, query, limit, predicate, true)
		if err != nil {
			return nil, false, err
		}
		hits, err = queryHits[K](ctx, tx, sqlText, args)
	}
	return hits, false, err
}

// ReadChunks reads raw stored vectors for docs in gen without joining the
// documents or stamps tables; callers must pair it with current document
// lookups when stale or deleted documents must be excluded. Duplicate keys are
// deduplicated before reading. Missing chunk rows or reclaimed storage are
// absent from the returned map. Values reflect the half-precision vectors
// pgvector stores.
func (s *Store[K, G]) ReadChunks(ctx context.Context, gen G, docs []K) (map[K][]vector.ChunkVector, error) {
	unique := deduplicateKeys(docs)
	if len(unique) == 0 {
		return map[K][]vector.ChunkVector{}, nil
	}
	if s.schema.SharedChunks {
		return s.readSharedChunks(ctx, s.db, gen, unique)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := s.readPerGenChunks(ctx, tx, false, gen, unique)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return nil, err
	}
	return result, nil
}

// ReadChunksTx reads raw stored vectors for docs in gen inside the caller's
// read transaction so catalog lookups and chunk reads share one snapshot. Like
// ReadChunks, it does not join the documents or stamps tables and may return
// rows for stale or deleted documents. Duplicate keys are deduplicated before
// reading. Missing chunk rows or reclaimed storage (visible to tx's snapshot)
// are absent from the returned map.
//
// In default per-generation storage, this acquires ACCESS SHARE on the
// generation's chunk table until tx ends. Under REPEATABLE READ, if another
// session retires and reclaims gen after tx's snapshot started, the storage
// lock fails; retry in a fresh transaction.
func (s *Store[K, G]) ReadChunksTx(ctx context.Context, tx *sql.Tx, gen G, docs []K) (map[K][]vector.ChunkVector, error) {
	if tx == nil {
		return nil, errors.New("pgvector: nil transaction")
	}
	unique := deduplicateKeys(docs)
	if len(unique) == 0 {
		return map[K][]vector.ChunkVector{}, nil
	}
	if s.schema.SharedChunks {
		return s.readSharedChunks(ctx, tx, gen, unique)
	}
	return s.readPerGenChunks(ctx, tx, true, gen, unique)
}

func deduplicateKeys[K comparable](docs []K) []K {
	if len(docs) == 0 {
		return nil
	}
	unique := make([]K, 0, len(docs))
	seen := make(map[K]struct{}, len(docs))
	for _, doc := range docs {
		if _, dup := seen[doc]; dup {
			continue
		}
		seen[doc] = struct{}{}
		unique = append(unique, doc)
	}
	return unique
}

func (s *Store[K, G]) readSharedChunks(ctx context.Context, q queryer, gen G, unique []K) (map[K][]vector.ChunkVector, error) {
	row, err := s.lookup(ctx, q, gen, false)
	if err != nil {
		return nil, err
	}
	return s.readChunkBatches(ctx, q, row.id, unique)
}

func (s *Store[K, G]) readPerGenChunks(ctx context.Context, tx *sql.Tx, callerTx bool, gen G, unique []K) (map[K][]vector.ChunkVector, error) {
	row, err := s.lookup(ctx, tx, gen, false)
	if err != nil {
		return nil, err
	}
	reclaimed, err := s.lockChunks(ctx, tx, gen, row, callerTx)
	if err != nil {
		return nil, fmt.Errorf("lock generation storage: %w", err)
	}
	if reclaimed {
		return map[K][]vector.ChunkVector{}, nil
	}
	return s.readChunkBatches(ctx, tx, row.id, unique)
}

func (s *Store[K, G]) readChunkBatches(ctx context.Context, q queryer, generationID int64, docs []K) (map[K][]vector.ChunkVector, error) {
	result := make(map[K][]vector.ChunkVector, len(docs))
	const batchSize = 512
	for batch := range slices.Chunk(docs, batchSize) {
		if err := s.readChunksBatch(ctx, q, generationID, batch, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (s *Store[K, G]) readChunksBatch(ctx context.Context, q queryer, generationID int64, batch []K, result map[K][]vector.ChunkVector) error {
	var args []any
	var query strings.Builder
	query.WriteString("SELECT c.doc_key, c.chunk_index, c.embedding::text FROM ")
	query.WriteString(s.chunkTable(generationID))
	query.WriteString(" c WHERE ")
	if s.schema.SharedChunks {
		query.WriteString("c.generation_id=$1 AND ")
		args = append(args, generationID)
	}
	query.WriteString("c.doc_key IN (")
	for i, doc := range batch {
		if i > 0 {
			query.WriteByte(',')
		}
		args = append(args, doc)
		query.WriteByte('$')
		query.WriteString(strconv.Itoa(len(args)))
	}
	query.WriteString(") ORDER BY c.doc_key, c.chunk_index")
	rows, err := q.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return fmt.Errorf("read generation chunks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var doc K
		var chunkIndex int
		var literal string
		if err := rows.Scan(&doc, &chunkIndex, &literal); err != nil {
			return fmt.Errorf("scan generation chunk: %w", err)
		}
		vec, err := vectorliteral.Parse(literal)
		if err != nil {
			return fmt.Errorf("parse chunk %d of %v: %w", chunkIndex, doc, err)
		}
		result[doc] = append(result[doc], vector.ChunkVector{ChunkIndex: chunkIndex, Vector: vec})
	}
	return rows.Err()
}

func (s *Store[K, G]) lockChunks(ctx context.Context, tx *sql.Tx, gen G, row generationRow, callerTx bool) (bool, error) {
	if callerTx {
		if _, err := tx.ExecContext(ctx, `SAVEPOINT kit_pgvector_lock_chunks`); err != nil {
			return false, err
		}
	}
	_, err := tx.ExecContext(ctx, "LOCK TABLE "+s.chunks(row.id)+" IN ACCESS SHARE MODE")
	if err == nil {
		if callerTx {
			if _, relErr := tx.ExecContext(ctx, `RELEASE SAVEPOINT kit_pgvector_lock_chunks`); relErr != nil {
				return false, relErr
			}
		}
		return false, nil
	}
	if ctx.Err() != nil {
		return false, errors.Join(err, ctx.Err())
	}
	if callerTx {
		if _, rbErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT kit_pgvector_lock_chunks`); rbErr != nil {
			return false, errors.Join(err, rbErr)
		}
		if _, relErr := tx.ExecContext(ctx, `RELEASE SAVEPOINT kit_pgvector_lock_chunks`); relErr != nil {
			return false, errors.Join(err, relErr)
		}
	} else {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			return false, errors.Join(err, fmt.Errorf("rollback failed query transaction: %w", rollbackErr))
		}
	}
	var lookupQ queryer = s.db
	if callerTx {
		lookupQ = tx
	}
	current, lookupErr := s.lookup(ctx, lookupQ, gen, false)
	if lookupErr != nil {
		return false, errors.Join(err, lookupErr)
	}
	if current.state != vector.StateRetired {
		return false, err
	}
	var exists bool
	if checkErr := lookupQ.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, s.chunks(current.id)).Scan(&exists); checkErr != nil {
		return false, errors.Join(err, fmt.Errorf("check retired generation storage: %w", checkErr))
	}
	if !exists {
		return true, nil
	}
	return false, err
}

// candidateQuery selects the nearest fresh chunks under the generation's
// metric and returns their stamp revision.
// The inner ORDER BY is distance alone; ties are broken by document key after
// the candidate limit. Default storage uses iterative scans where HNSW is
// supported and exact search otherwise. Shared storage searches exactly
// when the caller has not installed a vector index.
func (s *Store[K, G]) candidateQuery(row generationRow, query vector.Vector, limit int, predicate sqlquery.Predicate, exact bool) (string, []any, error) {
	id := row.id
	ext, docs, key := postgres.QuoteIdentifier(s.ext), postgres.QuoteIdentifier(s.schema.DocsTable), postgres.QuoteIdentifier(s.schema.IDColumn)
	ops := metricOps[row.metric]
	queryVector, err := halfvecFor(row.metric, query)
	if err != nil {
		return "", nil, fmt.Errorf("query vector: %w", err)
	}
	args := []any{queryVector, id}
	predicateSQL := strings.TrimSpace(predicate.SQL)
	if predicateSQL == "" && len(predicate.Args) != 0 {
		return "", nil, errors.New("pgvector: predicate args require SQL")
	}
	if predicateSQL != "" {
		var last int
		predicateSQL, last = postgres.RebasePlaceholders(predicateSQL, len(args))
		if used := last - len(args); used != len(predicate.Args) {
			return "", nil, fmt.Errorf("pgvector: source predicate has %d placeholders, but %d args", used, len(predicate.Args))
		}
		args = append(args, predicate.Args...)
		predicateSQL = " AND (" + predicateSQL + ")"
	}
	limitArg := len(args) + 1
	args = append(args, limit)
	distance := fmt.Sprintf(`c.embedding OPERATOR(%s.%s) $1::%s.halfvec`, ext, ops.operator, ext)
	order := distance
	if exact {
		order = "(" + distance + ") + 0" // An expression the vector index cannot serve.
	}
	filter := ""
	if s.schema.SharedChunks {
		filter = " AND c.generation_id=$2"
	}
	text := fmt.Sprintf(`SELECT candidate.doc_key,candidate.revision,candidate.score,candidate.chunk_index FROM (SELECT c.doc_key,stamp.revision,%s AS score,c.chunk_index FROM %s c JOIN %s d ON d.%s=c.doc_key JOIN %s stamp ON stamp.generation_id=$2 AND stamp.doc_key=d.%s WHERE stamp.revision IS NOT DISTINCT FROM d.%s%s%s ORDER BY %s LIMIT $%d) candidate ORDER BY candidate.score DESC,candidate.doc_key`,
		fmt.Sprintf(ops.score, distance), s.chunkTable(id), docs, key, s.stamps(), key, postgres.QuoteIdentifier(s.schema.RevisionColumn), filter, predicateSQL, order, limitArg)
	return text, args, nil
}

func queryHits[K comparable](ctx context.Context, tx *sql.Tx, text string, args []any) ([]vector.Hit[K], error) {
	rows, err := tx.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var hits []vector.Hit[K]
	for rows.Next() {
		var hit vector.Hit[K]
		if err := rows.Scan(&hit.Doc, &hit.Revision, &hit.Score, &hit.ChunkIndex); err != nil {
			return nil, err
		}
		hits = append(hits, hit)
	}
	return hits, rows.Err()
}
