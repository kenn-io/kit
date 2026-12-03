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

// TestWaitAbortRollsBackParkedTransactions times out a run while an actor
// is parked at its commit. Wait must report the timeout, and the abort must
// roll that transaction back: database/sql has already marked it done, so
// releasing the commit would otherwise commit its writes. Actor b runs one
// statement and then never finishes, so every order times out. The run's
// timeout passes on the bubble's fake clock.
func TestWaitAbortRollsBackParkedTransactions(t *testing.T) {
	t.Parallel()
	for _, driver := range sqliteDrivers {
		t.Run(driver, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				runs := 0
				orders := map[string]bool{}
				stmtsched.Explore(t, 100, func(run *stmtsched.Run) {
					runs++
					dsn := filepath.Join(dir, fmt.Sprintf("run%d.db", runs))
					plain, err := sql.Open(driver, dsn)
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
						if _, err := db.ExecContext(ctx, `SELECT 1`); err != nil {
							return err
						}
						<-ctx.Done()
						return ctx.Err()
					})
					_, err = run.Wait(500 * time.Millisecond)
					require.Error(t, err)
					assert.Contains(t, err.Error(), "b still running")
					assert.NotContains(t, err.Error(), "did not stop")
					order := run.Order()
					orders[order] = true

					_, err = plain.ExecContext(t.Context(), `INSERT INTO log VALUES ('after')`)
					require.NoError(t, err, "the aborted transaction still holds its lock")
					var committed int
					require.NoError(t, plain.QueryRowContext(t.Context(), `SELECT count(*) FROM log WHERE actor = 'a'`).Scan(&committed))
					// Only the order that ran a's commit before b keeps a's row.
					want := map[bool]int{true: 1, false: 0}[order == "a a b"]
					assert.Equal(t, want, committed, "order %q", order)
				})
				// "a b" aborts a at its commit, "b" aborts it at its insert.
				assert.Equal(t, map[string]bool{"a a b": true, "a b": true, "b": true}, orders)
			})
		})
	}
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
