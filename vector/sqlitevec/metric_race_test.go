package sqlitevec_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/internal/specrun"
	"go.kenn.io/kit/vector/internal/stmtsched"
	"go.kenn.io/kit/vector/sqlitevec"
)

// TestMetricLookupDuringCatalogUpgrade runs a search's generation lookup
// against a catalog from before metrics while another store upgrades it and
// creates an L2 generation, in every order of their SQL statements. The
// lookup must never report the L2 generation as cosine. Each run is also
// checked against vector/spec/MetricColumn.tla with everystate conform, so
// the model and this code cannot drift apart.
//
// Only statements that name the generations table or read its columns,
// and commits, are steps. The reader's statements read nothing else, and
// the writer's other statements change nothing the reader reads before its
// transaction commits, so leaving them out of the order misses no outcome.
func TestMetricLookupDuringCatalogUpgrade(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	schema := sqlitevec.Schema{
		DocsTable: "messages", IDColumn: "id", ContentColumn: "body", EmbedGenColumn: "embed_gen", VectorsPrefix: "message_vectors",
	}
	const generations = "message_vectors_generations"
	n := 0
	runs := stmtsched.Explore(t, 2000, func(run *stmtsched.Run) {
		ctx := t.Context()
		n++
		path := filepath.Join(dir, fmt.Sprintf("run%d.db", n))
		plain, err := openSQLiteTestDB(t, path)
		require.NoError(t, err)
		defer func() { assert.NoError(t, plain.Close()) }()
		_, err = plain.ExecContext(ctx, `CREATE TABLE messages (id INTEGER PRIMARY KEY, body TEXT, embed_gen INTEGER)`)
		require.NoError(t, err)
		_, err = sqlitevec.New[int64, int64](ctx, plain, schema)
		require.NoError(t, err)
		// A catalog from before metrics: no metric column, no generations.
		_, err = plain.ExecContext(ctx, `ALTER TABLE `+generations+` DROP COLUMN metric`)
		require.NoError(t, err)

		// The reader cannot add the column, so it falls back to cosine.
		uriPath := filepath.ToSlash(path)
		if !strings.HasPrefix(uriPath, "/") {
			uriPath = "/" + uriPath
		}
		readDB, err := openGatedSQLiteTestDB(t, (&url.URL{Scheme: "file", Path: uriPath, RawQuery: "mode=ro"}).String())
		require.NoError(t, err)
		defer func() { assert.NoError(t, readDB.Close()) }()
		reader, err := sqlitevec.New[int64, int64](ctx, readDB, schema)
		require.NoError(t, err)
		writeDB, err := openGatedSQLiteTestDB(t, path)
		require.NoError(t, err)
		defer func() { assert.NoError(t, writeDB.Close()) }()

		run.Gate = func(step stmtsched.Step) bool {
			return step.Actor == "reader" || step.Kind == "commit" ||
				strings.Contains(step.SQL, generations) || strings.Contains(step.SQL, "pragma_table_info")
		}
		observe := func() map[string]any { return observeSQLiteCatalog(t, plain, generations) }
		var trace specrun.Trace
		trace.Observe("", observe())
		lastRead, checks := -1, 0
		run.OnStep = func(step stmtsched.Step) {
			switch {
			case step.Actor == "reader" && strings.Contains(step.SQL, "pragma_table_info"):
				checks++
				lastRead = trace.Observe(map[bool]string{true: "ReaderCheck", false: "ReaderRecheck"}[checks == 1], observe())
			case step.Actor == "reader":
				lastRead = trace.Observe("ReaderRead", observe())
			case strings.HasPrefix(step.SQL, "ALTER TABLE"):
				trace.Observe("AddColumn", observe())
			case step.Kind == "commit":
				trace.Observe("WriterInsert", observe())
			}
		}

		var metric vector.Metric
		run.Go("reader", func(ctx context.Context) error {
			var err error
			metric, err = reader.GenerationMetricForTest(ctx, 1)
			return err
		})
		run.Go("writer", func(ctx context.Context) error {
			writer, err := sqlitevec.New[int64, int64](ctx, writeDB, schema)
			if err != nil {
				return err
			}
			return writer.EnsureGeneration(ctx, 1, vector.Generation{Model: "m", Dimensions: 3, Metric: vector.MetricL2}, sqlitevec.StateActive)
		})
		errs, err := run.Wait(30 * time.Second)
		require.NoError(t, err)
		require.NoError(t, errs["writer"])
		result := string(metric)
		if errors.Is(errs["reader"], sqlitevec.ErrGenerationNotFound) {
			result = "notfound"
		} else {
			require.NoError(t, errs["reader"])
			assert.Equal(t, vector.MetricL2, metric, "the only generation is L2")
		}
		require.GreaterOrEqual(t, lastRead, 0, "the reader ran no statement")
		trace.Amend(lastRead, "rpc", "done")
		trace.Amend(lastRead, "rresult", result)
		trace.Conform(t, "../spec", "MetricColumn.tla", "MetricColumn.cfg", 3)
	})
	t.Logf("explored %d orders", runs)
}

// observeSQLiteCatalog reads the spec's catalog variables through a handle
// no actor uses.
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
