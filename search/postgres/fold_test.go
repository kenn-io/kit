package postgres_test

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"unicode"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/search/postgres"
	"go.kenn.io/kit/search/textmatch"
	"go.kenn.io/kit/search/textmatch/textmatchtest"
)

func TestFoldBodyIsSafeToPaste(t *testing.T) {
	body := postgres.FoldBody("value")
	assert.NotContains(t, body, "?")
	assert.Negative(t, strings.IndexFunc(body, func(r rune) bool { return r < ' ' || r > '~' }),
		"first non-ASCII or control byte")
}

func TestFoldFastPathBranches(t *testing.T) {
	tx := foldTx(t)
	guards := topLevelCaseGuards(t, postgres.FoldBody("input"))
	require.Len(t, guards, 4, "expected lower, yo-wide, accented, and general-strip guards")
	query := "SELECT CASE" +
		" WHEN " + guards[0] + " THEN 'lower'" +
		" WHEN " + guards[1] + " THEN 'yo-wide'" +
		" WHEN " + guards[2] + " THEN 'accented'" +
		" WHEN " + guards[3] + " THEN 'general-strip'" +
		" ELSE 'general-translate' END FROM (SELECT $1::text AS input) AS v"
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "ascii", input: "Hello world", want: "lower"},
		{name: "unicode 15.1+ caseless emoji", input: "Hello \U0001fae9", want: "lower"},
		{name: "russian yo", input: "Отчёт", want: "yo-wide"},
		{name: "russian yo with unicode 15.1+ emoji", input: "Отчёт \U0001fae9", want: "yo-wide"},
		{name: "full-width", input: "日本語ＡＢＣ１２３", want: "yo-wide"},
		{name: "full-width with unicode 15.1+ emoji", input: "ＡＢＣ \U0001fae9", want: "yo-wide"},
		{name: "accented", input: "Café Über Straße", want: "accented"},
		{name: "accented with unicode 15.1+ emoji", input: "Café \U0001fae9", want: "accented"},
		{name: "nfd mark falls through", input: "Cafe\u0301", want: "general-strip"},
		{name: "accented with cyrillic short i falls through", input: "Café й", want: "general-strip"},
		{name: "mixed accented and full-width falls through", input: "Café Ａ", want: "general-translate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			require.NoError(t, tx.QueryRowContext(t.Context(), query, tc.input).Scan(&got))
			assert.Equal(t, tc.want, got)
		})
	}
}

// topLevelCaseGuards extracts the WHEN conditions of the outermost CASE in sql.
func topLevelCaseGuards(t *testing.T, sql string) []string {
	t.Helper()
	var guards []string
	depth, whenStart := 0, -1
	inQuote := false
	for i := 0; i < len(sql); {
		if inQuote {
			if sql[i] == '\'' {
				inQuote = false
			}
			i++
			continue
		}
		if sql[i] == '\'' {
			inQuote = true
			i++
			continue
		}
		if isIdentByte(sql[i]) {
			start := i
			for i < len(sql) && isIdentByte(sql[i]) {
				i++
			}
			switch sql[start:i] {
			case "CASE":
				depth++
			case "END":
				depth--
			case "WHEN":
				if depth == 1 {
					whenStart = i
				}
			case "THEN":
				if depth == 1 && whenStart >= 0 {
					guards = append(guards, strings.TrimSpace(sql[whenStart:start]))
					whenStart = -1
				}
			}
			continue
		}
		i++
	}
	return guards
}

func isIdentByte(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}

func TestFoldExamples(t *testing.T) {
	tx := foldTx(t)
	_, err := tx.ExecContext(t.Context(),
		`CREATE TEMP TABLE docs (id int PRIMARY KEY, body text NOT NULL) ON COMMIT DROP`)
	require.NoError(t, err)
	for i, e := range textmatchtest.Examples() {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO docs (id, body) VALUES ($1, $2)`, i, e.Text)
		require.NoError(t, err)
		contains := postgres.Contains("d.body", e.Query, postgres.Fold)
		contains.SQL = "d.id = ? AND " + contains.SQL
		contains.Args = append([]any{i}, contains.Args...)
		query, err := postgres.BuildLexical(postgres.LexicalRequest{
			Mapping:         postgres.LexicalMapping{SourceTable: "docs", SourceKey: "id", Vector: "to_tsvector('simple', 'x')"},
			Text:            "x",
			SourcePredicate: contains,
			CandidateLimit:  1,
		})
		require.NoError(t, err)
		hits, err := query.All(t.Context(), tx, func(*sql.Rows) (int, error) { return i, nil })
		require.NoError(t, err)
		assert.Equal(t, e.Match, len(hits) == 1, "%q in %q", e.Query, e.Text)
	}
}

// PostgreSQL can't call textmatch.Fold, so its SQL form is checked against
// every character it can store.
func TestFoldMatchesTextmatch(t *testing.T) {
	tx := foldTx(t)
	// Folding every code point can take longer than a statement timeout.
	_, err := tx.ExecContext(t.Context(), `SET LOCAL statement_timeout = 0`)
	require.NoError(t, err)
	//nolint:kennlint // benchtest: agreeing on every code point is the behavior under test
	rows, err := tx.QueryContext(t.Context(), `SELECT input, `+postgres.Fold("input")+` FROM (
		SELECT before || chr(code) || after AS input
		FROM generate_series(1, 1114111) AS code
		CROSS JOIN (VALUES ('', ''), ('a', ''), ('', 'b')) AS form(before, after)
		WHERE code NOT BETWEEN 55296 AND 57343
		UNION ALL SELECT U&'\0435\0323\0308'
		UNION ALL SELECT U&'\0401\0345\0300\0308'
		-- Full-width letters beside a common mapped letter and a rare one.
		UNION ALL SELECT U&'\FF21\00D8'
		UNION ALL SELECT U&'\FF21\0531'
		-- Combinations that cross the fast and general branches.
		UNION ALL SELECT U&'\FF21\0451'
		UNION ALL SELECT U&'\FF21\304C'
		UNION ALL SELECT U&'\00E9\0439'
		UNION ALL SELECT U&'\00E9\304C'
		UNION ALL SELECT U&'\00E9\FF21'
		UNION ALL SELECT U&'\00E9\00DF'
		UNION ALL SELECT U&'\00DF\0451'
		UNION ALL SELECT U&'\03C2\00E9'
		UNION ALL SELECT U&'\FB01\00E9'
		UNION ALL SELECT U&'\00E9\0323'
		UNION ALL SELECT U&'\0451a\03A3'
		UNION ALL SELECT U&'\00E9a\03A3'
		UNION ALL SELECT U&'\FF21a\03A3'
	) AS inputs`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	checked, wrong := 0, []string{}
	for rows.Next() {
		var input, column string
		require.NoError(t, rows.Scan(&input, &column))
		checked++
		if want := textmatch.Fold(input); column != want && len(wrong) < 20 {
			wrong = append(wrong, fmt.Sprintf("%+q: want %+q, got %+q", input, want, column))
		}
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, 3*(int(unicode.MaxRune)-2048)+17, checked)
	assert.Empty(t, wrong)
}

func TestFoldIgnoresColumnLocale(t *testing.T) {
	tx := foldTx(t)
	createFoldFunction(t, tx)
	// A case-insensitive column, on which regexps fail without another collation.
	_, err := tx.ExecContext(t.Context(),
		`CREATE COLLATION kit_fold_ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false)`)
	require.NoError(t, err)
	for _, collation := range []string{"C", "tr-x-icu", "kit_fold_ci"} {
		t.Run(collation, func(t *testing.T) {
			table := postgres.QuoteIdentifier("locale_" + collation)
			_, err := tx.ExecContext(t.Context(),
				`CREATE TEMP TABLE `+table+` (body text COLLATE `+postgres.QuoteIdentifier(collation)+`) ON COMMIT DROP`)
			require.NoError(t, err)
			for _, text := range []string{"ОТЧЁТ", "IRIS"} {
				_, err := tx.ExecContext(t.Context(), `INSERT INTO `+table+` (body) VALUES ($1)`, text)
				require.NoError(t, err)
				want := textmatch.Fold(text)
				var column, function string
				// Comparing with a "C" value fails if the result keeps a collation of
				// its own.
				require.NoError(t, tx.QueryRowContext(t.Context(),
					`SELECT `+postgres.Fold("body")+`, pg_temp.kit_fold(body) FROM `+table+
						` WHERE body = $1 AND `+postgres.Fold("body")+` = $2::text COLLATE "C"`,
					text, want).Scan(&column, &function))
				assert.Equal(t, want, column, "column %q", text)
				assert.Equal(t, want, function, "function %q", text)
			}
		})
	}

	var column, function sql.NullString
	require.NoError(t, tx.QueryRowContext(t.Context(),
		`SELECT `+postgres.Fold("body")+`, pg_temp.kit_fold(body) FROM (SELECT NULL::text AS body) AS input`).
		Scan(&column, &function))
	assert.False(t, column.Valid)
	assert.False(t, function.Valid)
}

// An app searching a large table needs folding to leave PostgreSQL free to
// scan it in parallel.
func TestContainsFoldScansInParallel(t *testing.T) {
	tx := foldTx(t)
	for _, statement := range []string{
		// Parallel workers can't read temporary tables.
		`CREATE TABLE kit_fold_parallel (body text NOT NULL)`,
		`INSERT INTO kit_fold_parallel SELECT 'Отчёт ' || n FROM generate_series(1, 100) AS n`,
		`ANALYZE kit_fold_parallel`,
		`SET LOCAL max_parallel_workers_per_gather = 2`,
		`SET LOCAL min_parallel_table_scan_size = 0`,
		`SET LOCAL parallel_setup_cost = 0`,
		`SET LOCAL parallel_tuple_cost = 0`,
	} {
		_, err := tx.ExecContext(t.Context(), statement)
		require.NoError(t, err)
	}
	contains := postgres.Contains("body", "отчет", postgres.Fold)
	where, _ := postgres.RebasePlaceholders(contains.SQL, 0)
	rows, err := tx.QueryContext(t.Context(),
		`EXPLAIN (COSTS OFF) SELECT body FROM kit_fold_parallel WHERE `+where, contains.Args...)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var plan []string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		plan = append(plan, line)
	}
	require.NoError(t, rows.Err())
	assert.Contains(t, strings.Join(plan, "\n"), "Parallel Seq Scan")
}

// foldTx returns a transaction that is rolled back when the test ends.
func foldTx(t *testing.T) *sql.Tx {
	t.Helper()
	dsn := os.Getenv("KIT_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("KIT_POSTGRES_TEST_DSN is not set")
	}
	db, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

// createFoldFunction creates pg_temp.kit_fold as a migration would.
func createFoldFunction(t *testing.T, tx *sql.Tx) {
	t.Helper()
	_, err := tx.ExecContext(t.Context(), `CREATE FUNCTION pg_temp.kit_fold(value text) RETURNS text
		LANGUAGE sql IMMUTABLE PARALLEL SAFE RETURN `+postgres.FoldBody("value"))
	require.NoError(t, err)
}
