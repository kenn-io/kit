package sqlitevec

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"go.kenn.io/kit/search/sqlquery"
	"go.kenn.io/kit/vector"
)

// GenerationInfo describes one registered generation.
type GenerationInfo[G comparable] struct {
	Key         G
	Fingerprint string
	Dimension   int
	State       State
	Metric      vector.Metric
}

// Generations lists every registered generation in creation order,
// whatever its state. LiveGenerations remains the search-time view.
func (s *Store[K, G]) Generations(ctx context.Context) ([]GenerationInfo[G], error) {
	var gens []GenerationInfo[G]
	err := s.readWithMetric(ctx, s.db, func(metric string) error {
		gens = nil
		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(
			`SELECT gen_key, fingerprint, dimension, state, %s FROM %s ORDER BY ordinal`,
			metric, s.generationsTable()))
		if err != nil {
			return fmt.Errorf("list generations: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var g GenerationInfo[G]
			if err := rows.Scan(&g.Key, &g.Fingerprint, &g.Dimension, &g.State, &g.Metric); err != nil {
				return fmt.Errorf("scan generation: %w", err)
			}
			canonical, err := g.Metric.Canonical()
			if err != nil {
				return fmt.Errorf("generation %v: %w", g.Key, err)
			}
			g.Metric = canonical
			gens = append(gens, g)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return gens, nil
}

// Snapshot is one read transaction pinned to a generation. It lets a
// caller export the generation's covered documents and their vectors as
// they stood at one instant, for replication to another backend. Close it
// when done; every method fails with sql.ErrTxDone after Close.
type Snapshot[K, G comparable] struct {
	store   *Store[K, G]
	tx      *sql.Tx
	gen     GenerationInfo[G]
	ordinal int64
}

// Snapshot opens a read transaction over gen. The returned Snapshot holds
// the transaction until Close.
func (s *Store[K, G]) Snapshot(ctx context.Context, gen G) (*Snapshot[K, G], error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin snapshot: %w", err)
	}
	var info GenerationInfo[G]
	var ordinal int64
	err = s.readWithMetric(ctx, tx, func(metric string) error {
		if err := tx.QueryRowContext(ctx, fmt.Sprintf(
			`SELECT ordinal, gen_key, fingerprint, dimension, state, %s FROM %s WHERE gen_key = ?`,
			metric, s.generationsTable()), gen).Scan(&ordinal, &info.Key, &info.Fingerprint, &info.Dimension, &info.State, &info.Metric); err != nil {
			return err
		}
		canonical, err := info.Metric.Canonical()
		if err != nil {
			return err
		}
		info.Metric = canonical
		return nil
	})
	if err != nil {
		_ = tx.Rollback()
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("generation %v: %w", gen, ErrGenerationNotFound)
		}
		return nil, fmt.Errorf("lookup generation %v: %w", gen, err)
	}
	return &Snapshot[K, G]{store: s, tx: tx, gen: info, ordinal: ordinal}, nil
}

// Generation returns the generation the snapshot is pinned to.
func (sn *Snapshot[K, G]) Generation() GenerationInfo[G] { return sn.gen }

// Close ends the read transaction. Calling it again is a no-op.
func (sn *Snapshot[K, G]) Close() error {
	if err := sn.tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return err
	}
	return nil
}

// DocQuery narrows which documents a Snapshot streams and which columns of
// the caller's documents table accompany each key. Columns and OrderBy are
// bare identifiers of that table; Where is a predicate over it aliased as d,
// with ? placeholders bound from Args in order.
type DocQuery struct {
	Columns []string
	Where   string
	Args    []any
	OrderBy []string
}

func (q DocQuery) validate() error {
	for _, c := range slices.Concat(q.Columns, q.OrderBy) {
		if !identifierPattern.MatchString(c) {
			return fmt.Errorf("invalid identifier %q", c)
		}
	}
	return nil
}

// qualify joins cols as columns of the documents table alias d.
func qualify(cols []string) string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = "d." + c
	}
	return strings.Join(out, ", ")
}

// CoveredDocs streams the documents the generation currently covers: the
// generation has stamped them and, with a revision column, the stamped
// revision still matches. This is the same freshness rule QueryGeneration
// applies, so an export never carries a stale or unstamped document. Each
// row holds the document key followed by q.Columns in order, sorted by
// q.OrderBy or, when empty, by key. Close the rows before the Snapshot.
func (sn *Snapshot[K, G]) CoveredDocs(ctx context.Context, q DocQuery) (*sql.Rows, error) {
	if err := q.validate(); err != nil {
		return nil, err
	}
	schema := sn.store.schema
	orderBy := q.OrderBy
	if len(orderBy) == 0 {
		orderBy = []string{schema.IDColumn}
	}
	where := sn.store.coveredPredicate("d", "stamp")
	if q.Where != "" {
		where += " AND (" + q.Where + ")"
	}
	query := fmt.Sprintf(`
SELECT %s
  FROM %s d
  LEFT JOIN %s stamp ON stamp.ordinal = ? AND %s
 WHERE %s
 ORDER BY %s`,
		qualify(append([]string{schema.IDColumn}, q.Columns...)), schema.DocsTable, sn.store.stampsTable(),
		sn.store.docKeyMatch("stamp", "d"), where, qualify(orderBy))
	rows, err := sn.tx.QueryContext(ctx, query, append([]any{sn.ordinal}, q.Args...)...)
	if err != nil {
		return nil, fmt.Errorf("covered documents: %w", err)
	}
	return rows, nil
}

// UncoveredCount counts the documents matching where (a predicate over the
// documents table aliased as d, with ? placeholders bound from args) that
// the generation does not currently cover. An empty where counts every
// uncovered document. A caller checks it before exporting so a generation
// still being filled is not replicated as complete.
func (sn *Snapshot[K, G]) UncoveredCount(ctx context.Context, where string, args ...any) (int64, error) {
	schema := sn.store.schema
	predicate := "NOT " + sn.store.coveredPredicate("d", "stamp")
	if where != "" {
		predicate += " AND (" + where + ")"
	}
	query := fmt.Sprintf(`
SELECT COUNT(*)
  FROM %s d
  LEFT JOIN %s stamp ON stamp.ordinal = ? AND %s
 WHERE %s`,
		schema.DocsTable, sn.store.stampsTable(), sn.store.docKeyMatch("stamp", "d"), predicate)
	var n int64
	if err := sn.tx.QueryRowContext(ctx, query, append([]any{sn.ordinal}, args...)...).Scan(&n); err != nil {
		return 0, fmt.Errorf("count uncovered documents: %w", err)
	}
	return n, nil
}

// Chunks returns doc's stored vectors for the generation in chunk order,
// decoded to float32. It reads whatever the generation holds for doc;
// pair it with CoveredDocs from the same Snapshot so only current
// documents are exported.
func (sn *Snapshot[K, G]) Chunks(ctx context.Context, doc K) ([]vector.ChunkVector, error) {
	return sn.store.readChunksOn(ctx, sn.tx, sn.ordinal, sn.gen.Dimension, doc)
}

// ReadChunks returns doc's raw stored vectors for gen in chunk order using q,
// which may be a caller-owned read transaction so chunk reads share one
// snapshot with catalog lookups. Like Snapshot.Chunks, it does not filter
// stale or deleted documents; pair it with current document lookups when needed.
func (s *Store[K, G]) ReadChunks(ctx context.Context, q sqlquery.Queryer, gen G, doc K) ([]vector.ChunkVector, error) {
	layout, err := s.lookupGenerationOn(ctx, q, gen)
	if err != nil {
		return nil, err
	}
	return s.readChunksOn(ctx, q, layout.ordinal, layout.dimension, doc)
}

func (s *Store[K, G]) readChunksOn(ctx context.Context, q sqlquery.Queryer, ordinal int64, dimension int, doc K) ([]vector.ChunkVector, error) {
	q, release, err := pinConn(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("read chunks for %v: %w", doc, err)
	}
	defer release()
	// Not canceled for the reason in execVec. One document has few rows.
	rows, err := q.QueryContext(context.WithoutCancel(ctx), fmt.Sprintf(`
SELECT c.chunk_index, v.embedding
  FROM %s c
  JOIN %s v ON v.rowid = c.vec_rowid
 WHERE c.ordinal = ? AND c.doc_key = ?
 ORDER BY c.chunk_index`, s.chunksTable(), s.vecTable(ordinal)), ordinal, doc)
	if err != nil {
		return nil, fmt.Errorf("read chunks for %v: %w", doc, err)
	}
	defer func() { _ = rows.Close() }()

	var chunks []vector.ChunkVector
	for ctx.Err() == nil && rows.Next() {
		var cv vector.ChunkVector
		var blob []byte
		if err := rows.Scan(&cv.ChunkIndex, &blob); err != nil {
			return nil, fmt.Errorf("scan chunk for %v: %w", doc, err)
		}
		cv.Vector, err = decodeVector(blob, dimension)
		if err != nil {
			return nil, fmt.Errorf("chunk %d of %v: %w", cv.ChunkIndex, doc, err)
		}
		chunks = append(chunks, cv)
	}
	if err := cmp.Or(rows.Err(), ctx.Err()); err != nil {
		return nil, fmt.Errorf("read chunks for %v: %w", doc, err)
	}
	return chunks, nil
}

// decodeVector decodes sqlite-vec's little-endian float32 blob and checks
// it against the generation's dimension.
func decodeVector(blob []byte, dimension int) (vector.Vector, error) {
	if len(blob) != dimension*4 {
		return nil, fmt.Errorf("embedding blob is %d bytes, expected %d for %d dimensions",
			len(blob), dimension*4, dimension)
	}
	out := make(vector.Vector, dimension)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4:]))
	}
	return out, nil
}
