//go:build !windows && cgo

package sqlitevec_test

import (
	"database/sql"
	"testing"

	_ "github.com/mattn/go-sqlite3"

	vecext "github.com/asg017/sqlite-vec-go-bindings/cgo"

	"go.kenn.io/kit/vector/internal/stmtsched"
)

func openSQLiteTestDB(tb testing.TB, dsn string) (*sql.DB, error) {
	tb.Helper()
	vecext.Auto()
	return sql.Open("sqlite3", dsn)
}

// openGatedSQLiteTestDB opens dsn so actors' statements stop at the
// stmtsched scheduler.
func openGatedSQLiteTestDB(tb testing.TB, dsn string) (*sql.DB, error) {
	tb.Helper()
	plain, err := openSQLiteTestDB(tb, dsn)
	if err != nil {
		return nil, err
	}
	defer func() { _ = plain.Close() }()
	return stmtsched.OpenDB(plain, dsn)
}
