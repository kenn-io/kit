package pgvector

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"iter"
	"math"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kit/search/postgres"
	"go.kenn.io/kit/search/sqlquery"
	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/internal/vectorliteral"
)

// Chunks accesses an application-owned table of halfvec chunks.
type Chunks[K comparable] struct {
	table, ext, keyBaseType string
}

const chunkKeyEqual = " OPERATOR(pg_catalog.=) "

// Chunk is one document's vector at a chunk index.
type Chunk[K comparable] struct {
	Doc        K
	ChunkIndex int
	Vector     vector.Vector
}

// ChunkPage contains raw hits and the maximum scan size used for the request.
type ChunkPage[K comparable] struct {
	Hits    []vector.Hit[K]
	ScanCap int
}

// AttachChunks resolves a table on the queryer's search path. Callers must use
// a trusted search path when attaching and using Chunks.
// The table must have non-null text or bigint doc_key and non-null integer or
// bigint chunk_index columns, and a fixed-dimension halfvec embedding column.
// Keys must be supported by database/sql for both binding and scanning.
func AttachChunks[K comparable](ctx context.Context, q sqlquery.Queryer, table string) (*Chunks[K], error) {
	query := sqlquery.Query{SQL: `SELECT n.nspname, c.relname, en.nspname, pg_catalog.format('%I.%I', kn.nspname, kt.typname)
FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
JOIN pg_catalog.pg_attribute k ON k.attrelid=c.oid AND k.attname='doc_key' AND NOT k.attisdropped
JOIN pg_catalog.pg_type kt ON kt.oid=k.atttypid JOIN pg_catalog.pg_namespace kn ON kn.oid=kt.typnamespace
JOIN pg_catalog.pg_attribute p ON p.attrelid=c.oid AND p.attname='chunk_index' AND NOT p.attisdropped
JOIN pg_catalog.pg_attribute a ON a.attrelid=c.oid AND a.attname='embedding' AND NOT a.attisdropped
JOIN pg_catalog.pg_type t ON t.oid=a.atttypid JOIN pg_catalog.pg_namespace en ON en.oid=t.typnamespace
JOIN pg_catalog.pg_depend d ON d.classid='pg_catalog.pg_type'::pg_catalog.regclass AND d.objid=t.oid AND d.refclassid='pg_catalog.pg_extension'::pg_catalog.regclass AND d.deptype='e'
JOIN pg_catalog.pg_extension e ON e.oid=d.refobjid AND e.extname='vector'
WHERE c.oid=pg_catalog.to_regclass($1) AND t.typname='halfvec' AND a.atttypmod > 0
AND k.attnotnull AND k.atttypid IN ('pg_catalog.text'::pg_catalog.regtype, 'pg_catalog.int8'::pg_catalog.regtype)
AND p.attnotnull AND p.atttypid IN ('pg_catalog.int4'::pg_catalog.regtype, 'pg_catalog.int8'::pg_catalog.regtype)`, Args: []any{postgres.QuoteIdentifier(table)}}
	type tableNames struct {
		schema, name, ext, keyBaseType string
	}
	names, err := query.All(ctx, q, func(rows *sql.Rows) (tableNames, error) {
		var name tableNames
		err := rows.Scan(&name.schema, &name.name, &name.ext, &name.keyBaseType)
		return name, err
	})
	if err != nil {
		return nil, fmt.Errorf("resolve chunk table: %w", err)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("pgvector: table %q requires non-null text or bigint doc_key, non-null integer or bigint chunk_index, and fixed-dimension halfvec embedding", table)
	}
	name := names[0]
	return &Chunks[K]{table: postgres.QuoteIdentifier(name.schema) + "." + postgres.QuoteIdentifier(name.name), ext: postgres.QuoteIdentifier(name.ext), keyBaseType: name.keyBaseType}, nil
}

// ReplaceTx deletes the selected documents' chunks and streams replacements.
// Keys must bind to non-NULL values.
// Triggers on the table must not skip inserts or deletes or change, move, or delete chunk rows.
// Pass keys as stored.
// Each vector must have the table's fixed dimension.
// Roll back tx on error. A nil sequence clears the selected documents.
// Callers must serialize replacements for each document through commit.
// tx must use READ COMMITTED isolation; ReplaceTx rejects other levels before
// deleting rows or reading chunks.
func (c *Chunks[K]) ReplaceTx(ctx context.Context, tx *sql.Tx, keys []K, chunks iter.Seq2[Chunk[K], error]) (int, error) {
	selected, err := selectedChunkKeys(ctx, tx, keys)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+c.table+" WHERE doc_key"+chunkKeyEqual+"ANY($1::"+c.keyBaseType+"[])", chunkKeyArray(selected, c.keyBaseType)); err != nil {
		return 0, fmt.Errorf("delete chunks: %w", err)
	}
	if chunks == nil {
		return 0, nil
	}
	selectedSet := make(map[any]struct{}, len(selected))
	for _, key := range selected {
		selectedSet[key] = struct{}{}
	}
	var args []any
	var values []string
	count := 0
	flush := func() error {
		if len(values) == 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO "+c.table+" (doc_key,chunk_index,embedding) VALUES "+strings.Join(values, ","), args...); err != nil {
			return err
		}
		args, values = nil, nil
		return nil
	}
	for chunk, err := range chunks {
		if err != nil {
			return 0, fmt.Errorf("read chunks: %w", err)
		}
		literal, err := chunkVector(chunk.Vector)
		if err != nil {
			return 0, fmt.Errorf("document %v chunk %d: %w", chunk.Doc, chunk.ChunkIndex, err)
		}
		key, err := chunkKey(chunk.Doc)
		if err != nil {
			return 0, fmt.Errorf("document key: %w", err)
		}
		if _, ok := selectedSet[key]; !ok {
			return 0, errors.New("pgvector: chunk document is outside the selected keys")
		}
		n := len(args) + 1
		values = append(values, fmt.Sprintf("($%d::%s,$%d::bigint,$%d::%s.halfvec)", n, c.keyBaseType, n+1, n+2, c.ext))
		args = append(args, key, chunk.ChunkIndex, literal)
		count++
		if len(values) == 200 {
			if err := flush(); err != nil {
				return 0, fmt.Errorf("insert chunks: %w", err)
			}
		}
	}
	if err := flush(); err != nil {
		return 0, fmt.Errorf("insert chunks: %w", err)
	}
	return count, nil
}

func selectedChunkKeys[K comparable](ctx context.Context, tx *sql.Tx, keys []K) ([]any, error) {
	if tx == nil {
		return nil, errors.New("pgvector: nil transaction")
	}
	if err := requireReadCommitted(ctx, tx, "ReplaceTx"); err != nil {
		return nil, err
	}
	selected := make([]any, len(keys))
	for i, key := range keys {
		value, err := chunkKey(key)
		if err != nil {
			return nil, fmt.Errorf("document key: %w", err)
		}
		if value == nil {
			return nil, errors.New("pgvector: selected document key is null")
		}
		selected[i] = value
	}
	return selected, nil
}

func chunkKey(key any) (driver.Value, error) {
	value, err := driver.DefaultParameterConverter.ConvertValue(key)
	if err != nil {
		return nil, err
	}
	if b, ok := value.([]byte); ok {
		if b == nil {
			return nil, nil
		}
		return string(b), nil
	}
	return value, nil
}

// chunkKeyArray converts validated driver values to a typed slice so pgx can
// encode the array parameter without server-side statement description (as in
// default_query_exec_mode=exec and simple_protocol).
func chunkKeyArray(keys []any, keyBaseType string) any {
	if len(keys) == 0 {
		if keyBaseType == "pg_catalog.int8" {
			return []int64{}
		}
		return []string{}
	}
	switch keys[0].(type) {
	case string:
		out := make([]string, len(keys))
		for i, k := range keys {
			s, ok := k.(string)
			if !ok {
				return chunkKeyMixedArray(keys, keyBaseType)
			}
			out[i] = s
		}
		return out
	case int64:
		out := make([]int64, len(keys))
		for i, k := range keys {
			n, ok := k.(int64)
			if !ok {
				return chunkKeyMixedArray(keys, keyBaseType)
			}
			out[i] = n
		}
		return out
	}
	return keys
}

func chunkKeyMixedArray(keys []any, keyBaseType string) any {
	if keyBaseType != "pg_catalog.int8" {
		return keys
	}
	out := make([]string, len(keys))
	for i, k := range keys {
		switch v := k.(type) {
		case int64:
			out[i] = strconv.FormatInt(v, 10)
		case string:
			out[i] = v
		default:
			return keys
		}
	}
	return out
}

// chunkVector formats the original components so halfvec rounds them exactly
// as an existing index does. It rejects vectors that round to zero.
func chunkVector(v vector.Vector) (string, error) {
	var nonzero bool
	for i, component := range v {
		value := float64(component)
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return "", fmt.Errorf("pgvector: vector component %d is non-finite", i)
		}
		// The smallest halfvec magnitude is 2^-24; half of it rounds to zero.
		nonzero = nonzero || math.Abs(value) > 0x1p-25
	}
	if !nonzero {
		return "", errors.New("pgvector: vector has zero norm")
	}
	return vectorliteral.Format(v), nil
}

type hnswSettings struct {
	efSearch      string
	iterativeScan string
	maxScanTuples int
}

func readHNSWSettings(ctx context.Context, tx *sql.Tx, ext, literal string) (hnswSettings, error) {
	// Loading the type registers pgvector's transaction-local settings.
	var loaded bool
	if err := tx.QueryRowContext(ctx, "SELECT $1::"+ext+".halfvec IS NOT NULL", literal).Scan(&loaded); err != nil {
		return hnswSettings{}, fmt.Errorf("load pgvector: %w", err)
	}
	var settings hnswSettings
	if err := tx.QueryRowContext(ctx, `SELECT current_setting('hnsw.ef_search'), current_setting('hnsw.iterative_scan'), current_setting('hnsw.max_scan_tuples')::int`).Scan(&settings.efSearch, &settings.iterativeScan, &settings.maxScanTuples); err != nil {
		return hnswSettings{}, fmt.Errorf("read hnsw settings: %w", err)
	}
	return settings, nil
}

// restoreHNSW undoes SearchTx's settings. It skips PostgreSQL errors, which
// abort tx, and still restores after Go-side errors such as a failed scan.
func restoreHNSW(ctx context.Context, tx *sql.Tx, resultErr error, previousEF, previousIterative string) error {
	if _, ok := errors.AsType[interface {
		error
		SQLState() string
	}](resultErr); ok {
		return resultErr
	}
	// Restore settings even if the search context expired while tx remains live.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := tx.ExecContext(cleanupCtx, `SELECT set_config('hnsw.ef_search', $1, true)`, previousEF); err != nil {
		resultErr = errors.Join(resultErr, fmt.Errorf("restore hnsw.ef_search: %w", err))
	}
	if _, err := tx.ExecContext(cleanupCtx, `SELECT set_config('hnsw.iterative_scan', $1, true)`, previousIterative); err != nil {
		resultErr = errors.Join(resultErr, fmt.Errorf("restore hnsw.iterative_scan: %w", err))
	}
	return resultErr
}

// SearchTx returns raw nearest chunks. The caller owns freshness, hydration,
// exhaustion decisions, and transaction completion. Roll back tx on error.
// The query vector must have the table's fixed dimension. The caller owns tx's
// settings; SearchTx temporarily changes and restores its HNSW settings.
// Keep all other queries out of tx from the start of SearchTx until it returns.
func (c *Chunks[K]) SearchTx(ctx context.Context, tx *sql.Tx, query vector.Vector, limit int) (page ChunkPage[K], resultErr error) {
	if tx == nil {
		return page, errors.New("pgvector: nil transaction")
	}
	literal, err := chunkVector(query)
	if err != nil {
		return page, err
	}
	settings, err := readHNSWSettings(ctx, tx, c.ext, literal)
	if err != nil {
		return page, err
	}
	limit = max(limit, 0)
	page.ScanCap = limit
	if settings.maxScanTuples > 0 {
		page.ScanCap = min(page.ScanCap, settings.maxScanTuples)
	}
	efSearch := min(max(page.ScanCap, 40), 1000)
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("SET LOCAL hnsw.ef_search = %d", efSearch)); err != nil {
		return page, fmt.Errorf("set hnsw.ef_search: %w", err)
	}
	defer func() { resultErr = restoreHNSW(ctx, tx, resultErr, settings.efSearch, settings.iterativeScan) }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL hnsw.iterative_scan = 'relaxed_order'`); err != nil {
		return page, fmt.Errorf("set hnsw.iterative_scan: %w", err)
	}
	distance := fmt.Sprintf("embedding OPERATOR(%s.<=>) $1::%s.halfvec", c.ext, c.ext)
	q := sqlquery.Query{SQL: fmt.Sprintf("WITH candidates AS MATERIALIZED (SELECT doc_key,chunk_index,%s AS distance FROM %s WHERE doc_key IS NOT NULL AND chunk_index IS NOT NULL AND embedding IS NOT NULL AND %s.l2_norm(embedding) > 0 ORDER BY %s LIMIT $2) SELECT doc_key,chunk_index,1-distance FROM candidates ORDER BY distance + 0, doc_key, chunk_index", distance, c.table, c.ext, distance), Args: []any{literal, page.ScanCap}}
	hits, err := q.All(ctx, tx, func(rows *sql.Rows) (vector.Hit[K], error) {
		var hit vector.Hit[K]
		var score float64
		if err := rows.Scan(&hit.Doc, &hit.ChunkIndex, &score); err != nil {
			return hit, err
		}
		hit.Score = float32(score)
		return hit, nil
	})
	if err != nil {
		return page, fmt.Errorf("search chunks: %w", err)
	}
	page.Hits = hits
	return page, nil
}
