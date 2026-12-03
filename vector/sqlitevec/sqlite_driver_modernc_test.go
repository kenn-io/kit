//go:build windows || !cgo

package sqlitevec_test

import (
	"database/sql"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	_ "modernc.org/sqlite/vec"

	"go.kenn.io/kit/vector/internal/stmtsched"
)

func openSQLiteTestDB(tb testing.TB, dsn string) (*sql.DB, error) {
	tb.Helper()
	return sql.Open("sqlite", sqliteTestDSN(dsn))
}

// openGatedSQLiteTestDB opens dsn so actors' statements stop at the
// stmtsched scheduler.
func openGatedSQLiteTestDB(tb testing.TB, dsn string) (*sql.DB, error) {
	tb.Helper()
	plain, err := sql.Open("sqlite", sqliteTestDSN(dsn))
	if err != nil {
		return nil, err
	}
	defer func() { _ = plain.Close() }()
	return stmtsched.OpenDB(plain, sqliteTestDSN(dsn))
}

func sqliteTestDSN(dsn string) string {
	// Disposable test databases don't need disk journals or crash durability.
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	return dsn + separator + "_pragma=synchronous(OFF)&_pragma=journal_mode(MEMORY)"
}
