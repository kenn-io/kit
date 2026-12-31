// Package pgvector implements vector.Store using PostgreSQL and pgvector.
// The caller owns the database connection and documents table. RevisionColumn
// must change whenever document content changes, including when a deleted
// document key is reused for replacement content. SaveDocuments requires schema
// USAGE, SELECT on generations, SELECT and UPDATE on documents, SELECT, INSERT,
// UPDATE, and DELETE on stamps, and SELECT, INSERT, and DELETE on chunks.
// SaveDocuments requires READ COMMITTED and a rollback on error. Retry a busy
// generation in a new transaction, and save documents in a consistent order.
// Stale keys correspond to input entries in order, including repeated keys.
// An open SaveDocuments transaction holds its generation lock until it ends;
// lifecycle operations wait. Keep transactions short and use lifecycle deadlines.
package pgvector

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"

	"go.kenn.io/kit/search/postgres"
)

// Schema names the source documents and managed tables.
type Schema struct {
	DocsTable      string
	IDColumn       string
	ContentColumn  string
	RevisionColumn string
	Prefix         string
	// SharedChunks uses a caller-installed {prefix}_chunks table with generation_id
	// bigint, doc_key matching the document key type and referencing it with
	// ON DELETE CASCADE, chunk_index integer or bigint, and embedding unbounded
	// halfvec. Its primary key is (generation_id, doc_key, chunk_index).
	// Without a caller-installed vector index, shared searches are exact. Kit
	// creates or tunes no vector index on this table; callers own any index they
	// add and its search behavior. Without the cascade, deleted documents' vectors
	// remain in storage but are never returned by searches. The default uses a chunk table
	// per generation, with an HNSW index through 4,000 dimensions and exact
	// search above that limit.
	SharedChunks bool
	// ChunksSchema optionally names a separate PostgreSQL schema that holds
	// per-generation chunk tables and HNSW indexes (default mode only). When
	// empty, chunk tables live in the connection's current schema. Placing
	// runtime-created chunk tables in a dedicated schema keeps the metadata
	// schema free of runtime CREATE privileges. The caller must create the
	// schema beforehand (Install does not create it) and grant the runtime
	// role USAGE and CREATE on it. Treat this setting as fixed once a store
	// has generations: changing it redirects lookups to the new schema, so
	// move existing chunk tables before switching ChunksSchema.
	ChunksSchema string
	// Begin opens write transactions; the store commits or rolls them back.
	// If nil, the store opens transactions on the database pool.
	Begin func(context.Context, *sql.TxOptions) (*sql.Tx, error)
}

func (s *Schema) validate() error {
	for name, value := range map[string]string{"docs table": s.DocsTable, "id column": s.IDColumn, "content column": s.ContentColumn, "revision column": s.RevisionColumn, "prefix": s.Prefix} {
		if !postgres.ValidIdentifier(value) || len(value) > 63 {
			return fmt.Errorf("invalid %s %q", name, value)
		}
	}
	if s.ChunksSchema != "" {
		if s.SharedChunks {
			return errors.New("chunks schema cannot be used with shared chunks")
		}
		if !postgres.ValidIdentifier(s.ChunksSchema) || len(s.ChunksSchema) > 63 {
			return fmt.Errorf("invalid chunks schema %q", s.ChunksSchema)
		}
	}
	// Leave room for a 19-digit generation ID and the HNSW index suffix.
	if len(s.Prefix) > 30 {
		return fmt.Errorf("prefix %q is too long", s.Prefix)
	}
	return nil
}

func extensionSchema(ctx context.Context, db *sql.DB, shared bool) (string, error) {
	var schema, version string
	err := db.QueryRowContext(ctx, `SELECT n.nspname, e.extversion FROM pg_extension e JOIN pg_namespace n ON n.oid=e.extnamespace WHERE e.extname='vector'`).Scan(&schema, &version)
	if err != nil {
		return "", fmt.Errorf("find pgvector: %w", err)
	}
	if !shared && !supportedVersion(version) {
		return "", fmt.Errorf("pgvector 0.8.0 or later required for iterative scans (found %s)", version)
	}
	return schema, nil
}

// supportedVersion accepts dot-separated numeric versions with at least three
// parts at or above 0.8.0.
func supportedVersion(version string) bool {
	parts := strings.Split(version, ".")
	if len(parts) < 3 {
		return false
	}
	var numbers [3]uint64
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return false
		}
		if i < len(numbers) {
			numbers[i] = n
		}
	}
	return numbers[0] > 0 || numbers[1] >= 8
}

// Store implements vector.Store. K must be supported by database/sql; generation
// keys are stored as text.
type Store[K comparable, G ~string] struct {
	db     *sql.DB
	schema Schema
	ext    string
	// metricColumn is set once the generations table records a metric.
	// Catalogs installed before metrics existed hold only cosine generations.
	// A store keeps checking until Install adds the column, so a store opened
	// before the upgrade reads metrics that other stores record after it.
	metricColumn atomic.Bool
}

// New attaches to installed tables without running DDL.
func New[K comparable, G ~string](ctx context.Context, db *sql.DB, schema Schema) (*Store[K, G], error) {
	if err := schema.validate(); err != nil {
		return nil, err
	}
	if db == nil {
		return nil, errors.New("db is nil")
	}
	ext, err := extensionSchema(ctx, db, schema.SharedChunks)
	if err != nil {
		return nil, err
	}
	s := &Store[K, G]{db: db, schema: schema, ext: ext}
	if err := checkCatalog(ctx, db, schema); err != nil {
		return nil, err
	}
	if _, err := s.hasMetricColumn(ctx, db); err != nil {
		return nil, err
	}
	if schema.SharedChunks {
		name := schema.Prefix + "_chunks"
		if err := checkTable(ctx, db, name, "generation_id,doc_key,chunk_index,embedding"); err != nil {
			return nil, fmt.Errorf("check table %s: %w", name, err)
		}
	}
	return s, nil
}

func (s *Store[K, G]) generations() string {
	return postgres.QuoteIdentifier(s.schema.Prefix + "_generations")
}

func (s *Store[K, G]) stamps() string { return postgres.QuoteIdentifier(s.schema.Prefix + "_stamps") }

func (s *Store[K, G]) chunks(id int64) string {
	table := postgres.QuoteIdentifier(fmt.Sprintf("%s_chunks_g%d", s.schema.Prefix, id))
	if s.schema.ChunksSchema != "" {
		return postgres.QuoteIdentifier(s.schema.ChunksSchema) + "." + table
	}
	return table
}

func (s *Store[K, G]) chunkTable(id int64) string {
	if s.schema.SharedChunks {
		return postgres.QuoteIdentifier(s.schema.Prefix + "_chunks")
	}
	return s.chunks(id)
}

func (s *Store[K, G]) begin(ctx context.Context) (*sql.Tx, error) {
	if s.schema.Begin != nil {
		return s.schema.Begin(ctx, nil)
	}
	return s.db.BeginTx(ctx, nil)
}

func (s *Store[K, G]) covered(doc, stamp string) string {
	return fmt.Sprintf(`(%s.doc_key IS NOT NULL AND %s.revision IS NOT DISTINCT FROM %s.%s)`, stamp, stamp, doc, postgres.QuoteIdentifier(s.schema.RevisionColumn))
}

// checkCatalog checks the columns used by the store without reading any rows.
func checkCatalog(ctx context.Context, db queryer, schema Schema) error {
	for _, table := range []struct{ name, columns string }{
		{schema.DocsTable, postgres.QuoteIdentifier(schema.IDColumn) + "," + postgres.QuoteIdentifier(schema.ContentColumn) + "," + postgres.QuoteIdentifier(schema.RevisionColumn)},
		{schema.Prefix + "_generations", "id,gen_key,fingerprint,dimension,state"},
		{schema.Prefix + "_stamps", "generation_id,doc_key,revision"},
	} {
		if err := checkTable(ctx, db, table.name, table.columns); err != nil {
			return fmt.Errorf("check table %s: %w", table.name, err)
		}
	}
	return nil
}

func checkTable(ctx context.Context, db queryer, name, columns string) error {
	rows, err := db.QueryContext(ctx, "SELECT "+columns+" FROM "+postgres.QuoteIdentifier(name)+" WHERE false")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	return rows.Err()
}

// hasMetricColumn reports whether the generations table has a metric column,
// checking the catalog through q until the column appears.
func (s *Store[K, G]) hasMetricColumn(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
},
) (bool, error) {
	if s.metricColumn.Load() {
		return true, nil
	}
	var present bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_attribute WHERE attrelid=pg_catalog.to_regclass($1) AND attname='metric' AND attnum>0 AND NOT attisdropped)`,
		s.generations()).Scan(&present); err != nil {
		return false, fmt.Errorf("check generation metric column: %w", err)
	}
	if present {
		s.metricColumn.Store(true)
	}
	return present, nil
}
