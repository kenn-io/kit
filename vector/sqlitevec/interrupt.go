package sqlitevec

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"

	"go.kenn.io/kit/search/sqlquery"
	"go.kenn.io/kit/vector"
)

// beginWrite starts a transaction that holds SQLite's write lock. Under WAL, a
// transaction that reads first fails at once with "database is locked" when
// another connection commits before its first write; the busy timeout applies
// only while waiting for the lock.
func (s *Store[K, G]) beginWrite(ctx context.Context) (*sql.Tx, error) {
	// A driver can report the busy timeout after ctx has ended.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, cmp.Or(ctx.Err(), err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE %s SET state = state WHERE 0`, s.generationsTable())); err != nil {
		_ = tx.Rollback()
		return nil, cmp.Or(ctx.Err(), err)
	}
	return tx, nil
}

// execVec writes one row of a vec0 table, or drops the table, without passing on
// cancellation. sqlite-vec prepares its row statements on first use in each
// connection. An interrupt during that step makes it use a null pointer, which
// ends the whole process. An interrupted drop leaves the connection with a
// broken table, and a later call that uses it crashes the same way.
func execVec(ctx context.Context, tx *sql.Tx, query string, args ...any) (sql.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return tx.ExecContext(context.WithoutCancel(ctx), query, args...)
}

// pinConn returns a single connection when db is a pool, so that waiting for a
// connection can be canceled even when the statement must not be.
func pinConn(ctx context.Context, db sqlquery.Queryer) (pinned sqlquery.Queryer, release func(), err error) {
	pool, ok := db.(*sql.DB)
	if !ok {
		return db, func() {}, ctx.Err()
	}
	conn, err := pool.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	return conn, func() { _ = conn.Close() }, nil
}

// warmRowLookup makes sqlite-vec prepare its row lookup on db's connection, so
// that a longer query that reads stored vectors can be canceled safely; see
// execVec. SQLite drops the lookup when the schema changes, for example in
// EnsureGeneration on another connection, so only a transaction keeps it.
func (s *Store[K, G]) warmRowLookup(ctx context.Context, db sqlquery.Queryer, ordinal int64) error {
	db, release, err := pinConn(ctx, db)
	if err != nil {
		return err
	}
	defer release()
	rows, err := db.QueryContext(context.WithoutCancel(ctx), fmt.Sprintf(`SELECT embedding FROM %s WHERE rowid = 0`, s.vecTable(ordinal)))
	if err != nil {
		return fmt.Errorf("sqlitevec: prepare vector lookup: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("sqlitevec: prepare vector lookup: %w", err)
	}
	return nil
}

// queryCandidates runs a search statement of this store. An inner-product
// search reads every stored vector, so it needs a warmed transaction. The
// caller closes the rows and then calls release.
func (s *Store[K, G]) queryCandidates(ctx context.Context, layout generationLayout, query string, args ...any) (rows *sql.Rows, release func(), err error) {
	if layout.metric != vector.MetricInnerProduct {
		rows, err = s.db.QueryContext(ctx, query, args...)
		return rows, func() {}, err
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	// BeginTx would close the connection on cancellation, which erases an
	// in-memory database, and _txlock=immediate would make it take the write
	// lock.
	finish := context.WithoutCancel(ctx)
	if _, err := conn.ExecContext(finish, "BEGIN DEFERRED"); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	release = func() {
		if _, err := conn.ExecContext(finish, "ROLLBACK"); err != nil {
			// Drop the connection, or its next user gets the open transaction.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = conn.Close()
	}
	err = s.warmRowLookup(ctx, conn, layout.ordinal)
	if err == nil {
		rows, err = conn.QueryContext(ctx, query, args...)
	}
	if err != nil {
		release()
		return nil, nil, err
	}
	return rows, release, nil
}
