package stmtsched_test

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"go.kenn.io/kit/vector/internal/stmtsched"
)

func TestExploreRunsEveryOrderOfStatements(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seen := map[string]bool{}
	runs := stmtsched.Explore(t, 100, func(run *stmtsched.Run) {
		dsn := filepath.Join(dir, fmt.Sprintf("run%d.db", len(seen)))
		plain, err := sql.Open("sqlite", dsn)
		require.NoError(t, err)
		defer func() { assert.NoError(t, plain.Close()) }()
		_, err = plain.ExecContext(t.Context(), `CREATE TABLE log (seq INTEGER PRIMARY KEY AUTOINCREMENT, actor TEXT)`)
		require.NoError(t, err)
		db, err := stmtsched.OpenDB(plain, dsn)
		require.NoError(t, err)
		defer func() { assert.NoError(t, db.Close()) }()

		for _, name := range []string{"a", "b"} {
			run.Go(name, func(ctx context.Context) error {
				for range 2 {
					if _, err := db.ExecContext(ctx, `INSERT INTO log (actor) VALUES (?)`, name); err != nil {
						return err
					}
				}
				return nil
			})
		}
		errs, err := run.Wait(10 * time.Second)
		require.NoError(t, err)
		require.NoError(t, errs["a"])
		require.NoError(t, errs["b"])

		rows, err := plain.QueryContext(t.Context(), `SELECT actor FROM log ORDER BY seq`)
		require.NoError(t, err)
		defer func() { assert.NoError(t, rows.Close()) }()
		var written []string
		for rows.Next() {
			var actor string
			require.NoError(t, rows.Scan(&actor))
			written = append(written, actor)
		}
		require.NoError(t, rows.Err())
		order := strings.Join(written, " ")
		assert.Equal(t, run.Order(), order, "statements run in the scheduled order")
		assert.False(t, seen[order], "order %s ran twice", order)
		seen[order] = true
	})
	// Two actors with two statements each have 4!/(2!2!) = 6 orders.
	assert.Equal(t, 6, runs)
	assert.Len(t, seen, 6)
}

// TestWaitAbortsARunThatBlocksInTheDatabase parks a transaction at its
// commit while another actor's insert waits on its lock. Wait must report
// the timeout, roll the transaction back, and leave no actor behind, so the
// database is writable again at once. The run's timeout passes on the
// bubble's fake clock.
func TestWaitAbortsARunThatBlocksInTheDatabase(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testWaitAbortsARunThatBlocksInTheDatabase)
}

func testWaitAbortsARunThatBlocksInTheDatabase(t *testing.T) {
	dir := t.TempDir()
	runs, timeouts := 0, 0
	stmtsched.Explore(t, 100, func(run *stmtsched.Run) {
		runs++
		dsn := filepath.Join(dir, fmt.Sprintf("run%d.db", runs)) + "?_pragma=busy_timeout(60000)"
		plain, err := sql.Open("sqlite", dsn)
		require.NoError(t, err)
		defer func() { assert.NoError(t, plain.Close()) }()
		_, err = plain.ExecContext(t.Context(), `CREATE TABLE log (actor TEXT)`)
		require.NoError(t, err)
		db, err := stmtsched.OpenDB(plain, dsn)
		require.NoError(t, err)
		defer func() { assert.NoError(t, db.Close()) }()

		run.Go("a", func(ctx context.Context) error {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(ctx, `INSERT INTO log VALUES ('a')`); err != nil {
				return err
			}
			return tx.Commit()
		})
		run.Go("b", func(ctx context.Context) error {
			_, err := db.ExecContext(ctx, `INSERT INTO log VALUES ('b')`)
			return err
		})
		_, err = run.Wait(500 * time.Millisecond)
		if err == nil {
			return
		}
		// Only the order a, b blocks: b waits on a's uncommitted insert.
		timeouts++
		assert.Equal(t, "a b", run.Order())
		assert.Contains(t, err.Error(), "b still running")
		assert.NotContains(t, err.Error(), "did not stop")
		fast, err := sql.Open("sqlite", filepath.Join(dir, fmt.Sprintf("run%d.db", runs)))
		require.NoError(t, err)
		defer func() { assert.NoError(t, fast.Close()) }()
		_, err = fast.ExecContext(t.Context(), `INSERT INTO log VALUES ('after')`)
		assert.NoError(t, err, "the aborted transaction still holds its lock")
	})
	assert.Equal(t, 1, timeouts)
}

func TestGateLetsUngatedStatementsRunWithThePreviousStep(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runs := 0
	stmtsched.Explore(t, 100, func(run *stmtsched.Run) {
		runs++
		dsn := filepath.Join(dir, fmt.Sprintf("run%d.db", runs))
		plain, err := sql.Open("sqlite", dsn)
		require.NoError(t, err)
		defer func() { assert.NoError(t, plain.Close()) }()
		db, err := stmtsched.OpenDB(plain, dsn)
		require.NoError(t, err)
		defer func() { assert.NoError(t, db.Close()) }()
		run.Gate = func(step stmtsched.Step) bool { return !strings.HasPrefix(step.SQL, "SELECT 0") }
		for _, name := range []string{"a", "b"} {
			run.Go(name, func(ctx context.Context) error {
				for _, q := range []string{`SELECT 0`, `SELECT 1`, `SELECT 0`} {
					if _, err := db.ExecContext(ctx, q); err != nil {
						return err
					}
				}
				return nil
			})
		}
		_, err = run.Wait(10 * time.Second)
		require.NoError(t, err)
		assert.Len(t, run.Steps(), 2, "only the gated statements are steps")
	})
	assert.Equal(t, 2, runs, "one gated statement each gives two orders")
}
