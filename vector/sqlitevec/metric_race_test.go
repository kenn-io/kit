package sqlitevec_test

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/internal/specrun"
	"go.kenn.io/kit/vector/sqlitevec"
)

type interceptQueryer struct {
	inner  *sql.DB
	before func(query string)
	after  func(query string)
}

func (q *interceptQueryer) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if q.before != nil {
		q.before(query)
	}
	rows, err := q.inner.QueryContext(ctx, query, args...)
	if q.after != nil {
		q.after(query)
	}
	return rows, err
}

// TestMetricLookupDuringCatalogUpgrade exercises a read-only store opened on a
// pre-metric catalog while another store adds the metric column and creates an
// L2 generation at each interleaving boundary, checking each run against
// vector/spec/MetricColumn.tla with everystate conform.
func TestMetricLookupDuringCatalogUpgrade(t *testing.T) {
	t.Parallel()
	schema := sqlitevec.Schema{
		DocsTable: "messages", IDColumn: "id", ContentColumn: "body", EmbedGenColumn: "embed_gen", VectorsPrefix: "message_vectors",
	}
	const generations = "message_vectors_generations"

	for _, when := range []string{"before_check", "between_check_and_read", "between_read_and_recheck", "after_read"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "test.db")
			plain, err := openSQLiteTestDB(t, path)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, plain.Close()) })
			_, err = plain.ExecContext(ctx, `CREATE TABLE messages (id INTEGER PRIMARY KEY, body TEXT, embed_gen INTEGER)`)
			require.NoError(t, err)
			setupStore, err := sqlitevec.New[int64, int64](ctx, plain, schema)
			require.NoError(t, err)
			if when == "between_read_and_recheck" {
				// Seed an existing legacy cosine generation so ReaderRead succeeds
				// before AddColumn commits and triggers ReaderRecheck + second read.
				require.NoError(t, setupStore.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3, Metric: vector.MetricCosine}, sqlitevec.StateActive))
			}
			_, err = plain.ExecContext(ctx, `ALTER TABLE `+generations+` DROP COLUMN metric`)
			require.NoError(t, err)

			uriPath := filepath.ToSlash(path)
			if !strings.HasPrefix(uriPath, "/") {
				uriPath = "/" + uriPath
			}
			readDB, err := openSQLiteTestDB(t, (&url.URL{Scheme: "file", Path: uriPath, RawQuery: "mode=ro"}).String())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, readDB.Close()) })
			reader, err := sqlitevec.New[int64, int64](ctx, readDB, schema)
			require.NoError(t, err)

			observe := func() map[string]any { return observeSQLiteCatalog(t, plain, generations) }
			var trace specrun.Trace
			trace.Observe("", observe())
			upgraded := false
			runUpgrade := func() {
				if upgraded {
					return
				}
				upgraded = true
				writer, werr := sqlitevec.New[int64, int64](ctx, plain, schema)
				require.NoError(t, werr)
				trace.Observe("AddColumn", observe())
				if when != "between_read_and_recheck" {
					require.NoError(t, writer.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3, Metric: vector.MetricL2}, sqlitevec.StateActive))
					trace.Observe("WriterInsert", observe())
				}
			}

			if when == "before_check" {
				runUpgrade()
			}
			checks, reads, lastRead := 0, 0, -1
			q := &interceptQueryer{
				inner: readDB,
				before: func(query string) {
					if when == "between_check_and_read" && checks == 1 && !strings.Contains(query, "pragma_table_info") {
						runUpgrade()
					}
					if when == "between_read_and_recheck" && reads == 1 && strings.Contains(query, "pragma_table_info") {
						runUpgrade()
					}
				},
				after: func(query string) {
					if strings.Contains(query, "pragma_table_info") {
						checks++
						action := "ReaderCheck"
						if checks > 1 {
							action = "ReaderRecheck"
						}
						lastRead = trace.Observe(action, observe())
						return
					}
					reads++
					lastRead = trace.Observe("ReaderRead", observe())
				},
			}

			metric, err := reader.LookupGenerationMetricOnForTest(ctx, q, 1)
			if when == "after_read" {
				runUpgrade()
			}
			var result string
			switch when {
			case "after_read":
				require.ErrorIs(t, err, sqlitevec.ErrGenerationNotFound)
				result = "notfound"
			case "between_read_and_recheck":
				require.NoError(t, err)
				assert.Equal(t, vector.MetricCosine, metric)
				assert.Equal(t, 2, checks, "recheck must observe the new column")
				assert.Equal(t, 2, reads, "recheck must re-read with the metric column")
				result = string(metric)
			default:
				require.NoError(t, err)
				assert.Equal(t, vector.MetricL2, metric, "the only generation is L2")
				result = string(metric)
			}
			require.GreaterOrEqual(t, lastRead, 0)
			trace.Amend(lastRead, "rgen", "g1")
			trace.Amend(lastRead, "rpc", "done")
			trace.Amend(lastRead, "rresult", result)
			trace.Conform(t, "../spec", "MetricColumn.tla", "MetricColumn.cfg", 2)
		})
	}
}

func observeSQLiteCatalog(t *testing.T, db *sql.DB, generations string) map[string]any {
	t.Helper()
	ctx := t.Context()
	var column bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pragma_table_info(?) WHERE name = 'metric')`, generations).Scan(&column))
	metric := "'cosine'"
	if column {
		metric = "COALESCE(metric, 'cosine')"
	}
	g1 := "none"
	err := db.QueryRowContext(ctx, `SELECT `+metric+` FROM `+generations+` WHERE gen_key = 1`).Scan(&g1)
	if !errors.Is(err, sql.ErrNoRows) {
		require.NoError(t, err)
	}
	return map[string]any{"column": column, "gens": map[string]string{"g1": g1, "g2": "none"}}
}
