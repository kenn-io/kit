// Package sqlitevec implements vector.Store on top of SQLite with the
// sqlite-vec extension. It is a reference backend: a worked example of the
// storage contract the vector flows depend on, built against sqlite-vec.
//
// The caller selects the SQLite driver and registers its sqlite-vec extension.
// Driver selection is independent of whether the application enables cgo.
// For modernc.org/sqlite, import both the driver and its extension:
//
//	import _ "modernc.org/sqlite"
//	import _ "modernc.org/sqlite/vec"
//	db, _ := sql.Open("sqlite", path)
//
// For github.com/mattn/go-sqlite3, register its extension before opening:
//
//	import _ "github.com/mattn/go-sqlite3"
//	import vecext "github.com/asg017/sqlite-vec-go-bindings/cgo"
//	vecext.Auto()
//	db, _ := sql.Open("sqlite3", path)
//
// The caller owns the documents table; this package owns a small set of
// vector tables derived from VectorsPrefix. Each generation gets its own
// vec0 virtual table sized to that generation's dimension, so generations
// with different model dimensions coexist while generations overlap.
// A replacement committed between a cosine scan and its final validation may
// be absent from that read and appear on the next one.
// Cosine reads scan vec0's storage in parallel on file-backed databases. When
// the main database is in memory, such as a private `:memory:` database, reads
// stay on vec0 `MATCH`. With `:memory:`, set `db.SetMaxOpenConns(1)` when
// concurrent operations must share one database because SQLite gives each
// connection a separate database.
package sqlitevec

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"sync/atomic"

	"go.kenn.io/kit/search/sqlquery"
	"go.kenn.io/kit/vector"
)

var identifierPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// State is a generation's role in the active/building lifecycle. Only
// building and active generations are searched; building sorts ahead of
// active so Merge keeps the newer generation's hit on overlap.
type State = vector.State

const (
	StatePending  = vector.StatePending
	StateBuilding = vector.StateBuilding
	StateActive   = vector.StateActive
	StateRetired  = vector.StateRetired
)

// Schema names the caller's documents table and the prefix for the
// vector tables this package manages. Every field must be a bare SQL
// identifier; values are validated before being interpolated into SQL.
type Schema struct {
	DocsTable      string // caller's documents table, e.g. "messages"
	IDColumn       string // primary key column, e.g. "id"
	ContentColumn  string // text to embed, e.g. "body"
	EmbedGenColumn string // nullable generation stamp, e.g. "embed_gen"
	VectorsPrefix  string // prefix for managed tables, e.g. "message_vectors"

	// RevisionColumn optionally names a column that changes whenever the
	// content changes, e.g. "last_modified". When set, SaveVectors stamps
	// a document only if its revision still matches the value read by
	// PendingForGeneration, and returns vector.ErrStale otherwise, so a
	// concurrent edit is never overwritten by a stale stamp. Leave it
	// empty only when documents are immutable while a fill runs.
	RevisionColumn string

	// VectorChunkSize optionally sets how many vectors sqlite-vec packs into
	// one stored chunk for generations created from now on; zero keeps the
	// sqlite-vec default of 1024. Reading one vector by row walks its
	// chunk's page chain, so large high-dimension chunks make exact filtered
	// queries slow. 64 keeps a 1024-dimension chunk to 64 4 KiB pages
	// without slowing KNN scans. Positive values must be multiples of 8.
	VectorChunkSize int
}

func (s Schema) validate() error {
	for name, value := range map[string]string{
		"docs table":       s.DocsTable,
		"id column":        s.IDColumn,
		"content column":   s.ContentColumn,
		"embed gen column": s.EmbedGenColumn,
		"vectors prefix":   s.VectorsPrefix,
	} {
		if !identifierPattern.MatchString(value) {
			return fmt.Errorf("invalid %s %q", name, value)
		}
	}
	if s.RevisionColumn != "" && !identifierPattern.MatchString(s.RevisionColumn) {
		return fmt.Errorf("invalid revision column %q", s.RevisionColumn)
	}
	if s.VectorChunkSize < 0 || s.VectorChunkSize%8 != 0 {
		return fmt.Errorf("invalid vector chunk size %d: use zero or a positive multiple of 8", s.VectorChunkSize)
	}
	return nil
}

// Store implements vector.Store[K, G] against SQLite + sqlite-vec. K is the
// caller's document key type and G its generation key type; both must be
// types database/sql can bind and scan (for example int64 or string).
type Store[K, G comparable] struct {
	db     *sql.DB
	schema Schema
	// metricColumn is set once the generations table records a metric. A
	// handle that cannot add the column, such as a read-only one, reads every
	// generation as cosine and keeps checking until a writer adds it.
	metricColumn atomic.Bool
}

// New returns a Store bound to db. The caller retains ownership of db. New
// creates the generations and chunks bookkeeping tables if they do not
// exist; per-generation vec0 tables are created by EnsureGeneration.
// New attempts to build missing document-key lookup indexes on existing data.
func New[K, G comparable](ctx context.Context, db *sql.DB, schema Schema) (*Store[K, G], error) {
	if err := schema.validate(); err != nil {
		return nil, err
	}
	if db == nil {
		return nil, errors.New("db is nil")
	}
	s := &Store[K, G]{db: db, schema: schema}
	if _, err := db.ExecContext(ctx, fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS %s (
    ordinal     INTEGER PRIMARY KEY,
    gen_key     UNIQUE,
    fingerprint TEXT NOT NULL,
    dimension   INTEGER NOT NULL,
    state       TEXT NOT NULL,
    metric      TEXT
);
CREATE TABLE IF NOT EXISTS %s (
    ordinal     INTEGER NOT NULL,
    doc_key     NOT NULL,
    chunk_index INTEGER NOT NULL,
    vec_rowid   INTEGER NOT NULL,
    PRIMARY KEY (ordinal, doc_key, chunk_index)
);
CREATE TABLE IF NOT EXISTS %s (
    ordinal  INTEGER NOT NULL,
    doc_key  NOT NULL,
    revision,
    PRIMARY KEY (ordinal, doc_key)
);
CREATE INDEX IF NOT EXISTS %s ON %s (ordinal, vec_rowid);
CREATE INDEX IF NOT EXISTS %s ON %s (doc_key, ordinal, vec_rowid);
CREATE INDEX IF NOT EXISTS %s ON %s (doc_key, revision);`,
		s.generationsTable(), s.chunksTable(), s.stampsTable(),
		s.chunksByVectorIndex(), s.chunksTable(),
		s.chunksByDocIndex(), s.chunksTable(),
		s.stampsByDocRevisionIndex(), s.stampsTable())); err != nil {
		return nil, fmt.Errorf("create bookkeeping tables: %w", err)
	}
	if err := s.ensureMetricColumn(ctx); err != nil {
		return nil, err
	}
	var indexesExist bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = ?) AND EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = ?)`,
		s.stampsByDocNumericIndex(), s.chunksByDocNumericIndex()).Scan(&indexesExist); err != nil {
		return nil, fmt.Errorf("check numeric document key indexes: %w", err)
	}
	if !indexesExist {
		// Queries stay correct without these indexes. A read-only handle or a
		// writer holding the lock must not stop New.
		_, _ = db.ExecContext(ctx, fmt.Sprintf(`
CREATE INDEX IF NOT EXISTS %s ON %s (ordinal, %s, doc_key);
CREATE INDEX IF NOT EXISTS %s ON %s (ordinal, %s, doc_key);`,
			s.stampsByDocNumericIndex(), s.stampsTable(), numericDocKey("doc_key"),
			s.chunksByDocNumericIndex(), s.chunksTable(), numericDocKey("doc_key")))
	}
	return s, nil
}

// ensureMetricColumn adds the metric column to a generations table created
// before generations recorded a metric. A NULL metric is cosine. When the
// column cannot be added, the store treats every generation as cosine and
// rejects other metrics until the column appears.
func (s *Store[K, G]) ensureMetricColumn(ctx context.Context) error {
	if present, err := s.hasMetricColumn(ctx, s.db); err != nil || present {
		return err
	}
	_, alterErr := s.db.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN metric TEXT`, s.generationsTable()))
	// A concurrent New may have added the column first.
	if _, err := s.hasMetricColumn(ctx, s.db); err != nil {
		return errors.Join(alterErr, err)
	}
	return nil
}

// hasMetricColumn reports whether the generations table has a metric column in
// q's schema view. Only autocommit reads on s.db consult or populate the
// store-wide cache: an explicit WAL read transaction pinned before a concurrent
// ALTER TABLE still observes the pre-alter schema and must check q directly.
func (s *Store[K, G]) hasMetricColumn(ctx context.Context, q sqlquery.Queryer) (bool, error) {
	useCache := q == s.db
	if useCache && s.metricColumn.Load() {
		return true, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT EXISTS (SELECT 1 FROM pragma_table_info(?) WHERE name = 'metric')`, s.generationsTable())
	if err != nil {
		return false, fmt.Errorf("check generation metric column: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var present bool
	if rows.Next() {
		if err := rows.Scan(&present); err != nil {
			return false, fmt.Errorf("check generation metric column: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("check generation metric column: %w", err)
	}
	if useCache && present {
		s.metricColumn.Store(true)
	}
	return present, nil
}

// readWithMetric calls read with the select expression for a generation's
// metric: the metric column, or 'cosine' while the column does not exist.
//
// The column check and read are separate statements. Another store can add
// the column and create an L2 generation between them, and a read without
// the column would report that generation as cosine. So a read without the
// column checks again, and reads again with the column if it has appeared.
// Without it at the second check, it was absent during the read too, and
// every generation then was cosine: Kit never drops the column, and creates
// other metrics only once it exists. vector/spec/MetricColumn.tla models
// this protocol; it fails without the second check.
func (s *Store[K, G]) readWithMetric(ctx context.Context, q sqlquery.Queryer, read func(metric string) error) error {
	const withColumn = "COALESCE(metric, 'cosine')"
	present, err := s.hasMetricColumn(ctx, q)
	if err != nil {
		return err
	}
	if present {
		return read(withColumn)
	}
	if err := read("'cosine'"); err != nil {
		return err
	}
	if present, err = s.hasMetricColumn(ctx, q); err != nil || !present {
		return err
	}
	return read(withColumn)
}

func (s *Store[K, G]) generationsTable() string { return s.schema.VectorsPrefix + "_generations" }
func (s *Store[K, G]) chunksTable() string      { return s.schema.VectorsPrefix + "_chunks" }
func (s *Store[K, G]) stampsTable() string      { return s.schema.VectorsPrefix + "_stamps" }
func (s *Store[K, G]) chunksByVectorIndex() string {
	return s.schema.VectorsPrefix + "_chunks_by_vector"
}
func (s *Store[K, G]) chunksByDocIndex() string { return s.schema.VectorsPrefix + "_chunks_by_doc" }
func (s *Store[K, G]) stampsByDocRevisionIndex() string {
	return s.schema.VectorsPrefix + "_stamps_by_doc_revision"
}

func (s *Store[K, G]) stampsByDocNumericIndex() string {
	return s.schema.VectorsPrefix + "_stamps_by_doc_numeric"
}

func (s *Store[K, G]) chunksByDocNumericIndex() string {
	return s.schema.VectorsPrefix + "_chunks_by_doc_numeric"
}

func (s *Store[K, G]) vecTable(ordinal int64) string {
	return fmt.Sprintf("%s_v%d", s.schema.VectorsPrefix, ordinal)
}

// EnsureGeneration registers gen with model's vector-space fingerprint,
// dimension, and the given state, creating its vec0 table on first use.
// Calling it again updates only the state; a generation's vector space is
// fixed once created. A retired generation stays retired: ensuring it as
// retired is a no-op that does not recreate reclaimed storage, and any other
// state is an error. Use Activate to publish a covered generation.
func (s *Store[K, G]) EnsureGeneration(ctx context.Context, gen G, model vector.Generation, state State) error {
	if model.Dimensions <= 0 {
		return fmt.Errorf("generation dimension must be positive, got %d", model.Dimensions)
	}
	metric, err := model.Metric.Canonical()
	if err != nil {
		return err
	}
	fingerprint := model.Fingerprint()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin ensure generation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	current, found, err := s.generationStateTx(ctx, tx, gen)
	if err != nil {
		return err
	}
	if found && current == StateRetired {
		if state == StateRetired {
			return nil
		}
		return fmt.Errorf("generation %v: %w and cannot become %s", gen, ErrRetired, state)
	}

	hasMetric, err := s.hasMetricColumn(ctx, tx)
	if err != nil {
		return err
	}
	if !hasMetric && metric != vector.MetricCosine {
		// Retry adding the column once when New could not add it (for example
		// because the handle was temporarily busy or query_only). Under WAL,
		// a concurrent commit before this write may still return
		// SQLITE_BUSY_SNAPSHOT and surface a clear error. Do not cache
		// s.metricColumn until tx.Commit() succeeds because SQLite rolls back
		// DDL on transaction abort.
		if _, alterErr := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN metric TEXT`, s.generationsTable())); alterErr == nil {
			hasMetric = true
		} else if present, checkErr := s.hasMetricColumn(ctx, tx); checkErr == nil && present {
			hasMetric = true
		} else {
			return fmt.Errorf("generation %v: %s needs a metric column on %s; open the store with a writable handle: %w", gen, metric, s.generationsTable(), alterErr)
		}
	}
	insert := "INSERT INTO %s (gen_key, fingerprint, dimension, state, metric) VALUES (?, ?, ?, ?, ?)"
	args := []any{gen, fingerprint, model.Dimensions, string(state), string(metric)}
	if !hasMetric {
		insert = "INSERT INTO %s (gen_key, fingerprint, dimension, state) VALUES (?, ?, ?, ?)"
		args = args[:4]
	}
	res, err := tx.ExecContext(ctx, fmt.Sprintf(insert+`
ON CONFLICT(gen_key) DO UPDATE SET state = excluded.state
WHERE fingerprint = excluded.fingerprint AND dimension = excluded.dimension`, s.generationsTable()), args...)
	if err != nil {
		return fmt.Errorf("upsert generation: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("upsert generation rows: %w", err)
	} else if n == 0 {
		return fmt.Errorf("generation %v already exists with different model fingerprint or dimension", gen)
	}

	layout, err := s.lookupGenerationTx(ctx, tx, gen)
	if err != nil {
		return err
	}
	chunkSize := ""
	if s.schema.VectorChunkSize > 0 {
		chunkSize = fmt.Sprintf(", chunk_size=%d", s.schema.VectorChunkSize)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(
		`CREATE VIRTUAL TABLE IF NOT EXISTS %s USING vec0(embedding float[%d] distance_metric=%s%s)`,
		s.vecTable(layout.ordinal), layout.dimension, vec0DistanceMetric(layout.metric), chunkSize)); err != nil {
		return fmt.Errorf("create vec0 table: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit ensure generation: %w", err)
	}
	if hasMetric {
		s.metricColumn.Store(true)
	}
	return nil
}

// SetGenerationState transitions gen to state. The caller owns the
// active/building lifecycle; this only records the decision. A retired
// generation cannot leave retired, because Reclaim may already have dropped
// its vectors. Activate is the checked way to publish a generation.
func (s *Store[K, G]) SetGenerationState(ctx context.Context, gen G, state State) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin set generation state: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	current, found, err := s.generationStateTx(ctx, tx, gen)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("generation %v: %w", gen, ErrGenerationNotFound)
	}
	if current == StateRetired && state != StateRetired {
		return fmt.Errorf("generation %v: %w and cannot become %s", gen, ErrRetired, state)
	}
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf(`UPDATE %s SET state = ? WHERE gen_key = ?`, s.generationsTable()),
		string(state), gen); err != nil {
		return fmt.Errorf("set generation state: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit generation state: %w", err)
	}
	return nil
}

// generationStateTx reads gen's state inside tx. found is false when gen was
// never ensured.
func (s *Store[K, G]) generationStateTx(ctx context.Context, tx *sql.Tx, gen G) (State, bool, error) {
	var state string
	err := tx.QueryRowContext(ctx, fmt.Sprintf(
		`SELECT state FROM %s WHERE gen_key = ?`, s.generationsTable()), gen).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read generation %v state: %w", gen, err)
	}
	return State(state), true, nil
}

// generationLayout is what queries need to know about a generation.
type generationLayout struct {
	ordinal   int64
	dimension int
	metric    vector.Metric
}

// vec0DistanceMetric names the vec0 KNN metric. vec0 has no inner-product
// metric; inner-product generations never use vec0 MATCH and rank with
// innerProductDistanceSQL instead, so their table keeps the l2 default.
func vec0DistanceMetric(metric vector.Metric) string {
	if metric == vector.MetricCosine {
		return "cosine"
	}
	return "l2"
}

func (s *Store[K, G]) lookupGeneration(ctx context.Context, gen G) (generationLayout, error) {
	return s.lookupGenerationOn(ctx, s.db, gen)
}

func (s *Store[K, G]) lookupGenerationTx(ctx context.Context, tx *sql.Tx, gen G) (generationLayout, error) {
	return s.lookupGenerationOn(ctx, tx, gen)
}

type rowScanner interface{ Scan(dest ...any) error }

func (s *Store[K, G]) scanGeneration(row rowScanner, gen G) (generationLayout, error) {
	var layout generationLayout
	var metric string
	if err := row.Scan(&layout.ordinal, &layout.dimension, &metric); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return generationLayout{}, fmt.Errorf("generation %v: %w", gen, ErrGenerationNotFound)
		}
		return generationLayout{}, fmt.Errorf("lookup generation %v: %w", gen, err)
	}
	canonical, err := vector.Metric(metric).Canonical()
	if err != nil {
		return generationLayout{}, fmt.Errorf("generation %v: %w", gen, err)
	}
	layout.metric = canonical
	return layout, nil
}
