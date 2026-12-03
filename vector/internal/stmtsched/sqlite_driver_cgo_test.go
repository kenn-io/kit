//go:build !windows && cgo

package stmtsched_test

import _ "github.com/mattn/go-sqlite3"

// sqliteDrivers are the SQLite drivers Kit's stores run on in this build.
// mattn commits under context.Background, so a released commit succeeds
// even after its actor's context is canceled; modernc fails it.
var sqliteDrivers = []string{"sqlite", "sqlite3"}
