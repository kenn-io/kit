//go:build windows || !cgo

package sqlitevec_test

import (
	"database/sql"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	_ "modernc.org/sqlite/vec"
)

func openSQLiteTestDB(tb testing.TB, dsn string) (*sql.DB, error) {
	tb.Helper()
	return sql.Open("sqlite", sqliteTestDSN(dsn))
}

func sqliteTestDSN(dsn string) string {
	// Disposable test databases don't need disk journals or crash durability,
	// unless the test explicitly configures a journal mode (e.g. WAL tests).
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	if strings.Contains(dsn, "journal_mode") {
		return dsn + separator + "_pragma=synchronous(OFF)"
	}
	return dsn + separator + "_pragma=synchronous(OFF)&_pragma=journal_mode(MEMORY)"
}
