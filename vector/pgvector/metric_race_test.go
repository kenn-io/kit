package pgvector_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/internal/specrun"
	"go.kenn.io/kit/vector/internal/stmtsched"
	"go.kenn.io/kit/vector/pgvector"
)

// TestMetricLookupDuringInstall runs SaveVectors' locked generation lookup
// against a catalog from before metrics while another store runs Install
// and creates an L2 generation, in every order of their SQL statements.
// The lookup must never report the L2 generation as cosine: SaveVectors
// would scale its vectors. Each run is also checked against
// vector/spec/MetricColumn.tla with everystate conform.
//
// Only statements that name the generations table or read column metadata,
// and commits, are steps. The reader's statements read nothing else, and
// the writer's other statements change nothing the reader reads before its
// transaction commits, so leaving them out of the order misses no outcome.
func TestMetricLookupDuringInstall(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("KIT_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("KIT_POSTGRES_TEST_DSN is not set")
	}
	ctx := t.Context()
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, admin.Close()) })
	_, err = admin.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS vector`)
	require.NoError(t, err)
	schema := pgvector.Schema{DocsTable: "docs", IDColumn: "id", ContentColumn: "body", RevisionColumn: "revision", Prefix: "vectors"}
	const generations = "vectors_generations"
	base := uniqueName(t, "metric_race")
	n := 0
	runs := stmtsched.Explore(t, 2000, func(run *stmtsched.Run) {
		n++
		name := fmt.Sprintf("%s_%d", base, n)
		_, err := admin.ExecContext(ctx, `CREATE SCHEMA `+name)
		require.NoError(t, err)
		defer func() {
			// Wait stops a failed run's actors, so no transaction should
			// hold a lock here; the timeout reports one that does.
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			_, err := admin.ExecContext(cleanup, `DROP SCHEMA `+name+` CASCADE`)
			assert.NoError(t, err)
		}()
		u, err := url.Parse(dsn)
		require.NoError(t, err)
		q := u.Query()
		q.Set("search_path", name)
		u.RawQuery = q.Encode()
		plain, err := sql.Open("pgx", u.String())
		require.NoError(t, err)
		defer func() { assert.NoError(t, plain.Close()) }()
		_, err = plain.ExecContext(ctx, `CREATE TABLE docs (id BIGINT PRIMARY KEY, body TEXT, revision INTEGER)`)
		require.NoError(t, err)
		require.NoError(t, pgvector.Install(ctx, plain, schema))
		// A catalog from before metrics: no metric column, no generations.
		_, err = plain.ExecContext(ctx, `ALTER TABLE `+generations+` DROP COLUMN metric`)
		require.NoError(t, err)

		readDB, err := stmtsched.OpenDB(plain, u.String())
		require.NoError(t, err)
		defer func() { assert.NoError(t, readDB.Close()) }()
		reader, err := pgvector.New[int64, string](ctx, readDB, schema)
		require.NoError(t, err)
		writeDB, err := stmtsched.OpenDB(plain, u.String())
		require.NoError(t, err)
		defer func() { assert.NoError(t, writeDB.Close()) }()

		run.Gate = func(step stmtsched.Step) bool {
			return step.Actor == "reader" || step.Kind == "commit" ||
				strings.Contains(step.SQL, generations) || strings.Contains(step.SQL, "pg_attribute")
		}
		observe := func() map[string]any { return observePostgresCatalog(t, plain, generations) }
		var trace specrun.Trace
		trace.Observe("", observe())
		lastRead, checks := -1, 0
		run.OnStep = func(step stmtsched.Step) {
			switch {
			case step.Actor == "reader" && strings.Contains(step.SQL, "pg_attribute"):
				checks++
				lastRead = trace.Observe(map[bool]string{true: "ReaderCheck", false: "ReaderRecheck"}[checks == 1], observe())
			case step.Actor == "reader":
				lastRead = trace.Observe("ReaderRead", observe())
			case strings.Contains(step.SQL, "ADD COLUMN IF NOT EXISTS metric"):
				trace.Observe("AddColumn", observe())
			case step.Kind == "commit":
				trace.Observe("WriterInsert", observe())
			}
		}

		var metric vector.Metric
		run.Go("reader", func(ctx context.Context) error {
			var err error
			metric, err = reader.LockedGenerationMetricForTest(ctx, "g1")
			return err
		})
		run.Go("writer", func(ctx context.Context) error {
			if err := pgvector.Install(ctx, writeDB, schema); err != nil {
				return err
			}
			writer, err := pgvector.New[int64, string](ctx, writeDB, schema)
			if err != nil {
				return err
			}
			return writer.EnsureGeneration(ctx, "g1", vector.Generation{Model: "m", Dimensions: 3, Metric: vector.MetricL2}, vector.StateActive)
		})
		errs, err := run.Wait(30 * time.Second)
		require.NoError(t, err)
		require.NoError(t, errs["writer"])
		result := string(metric)
		if errors.Is(errs["reader"], vector.ErrGenerationNotFound) {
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

// observePostgresCatalog reads the spec's catalog variables through a
// handle no actor uses.
func observePostgresCatalog(t *testing.T, db *sql.DB, generations string) map[string]any {
	t.Helper()
	ctx := t.Context()
	var column bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_attribute WHERE attrelid=pg_catalog.to_regclass($1) AND attname='metric' AND attnum>0 AND NOT attisdropped)`, generations).Scan(&column))
	metric := "'cosine'"
	if column {
		metric = "COALESCE(metric,'cosine')"
	}
	g1 := "none"
	err := db.QueryRowContext(ctx, `SELECT `+metric+` FROM `+generations+` WHERE gen_key = 'g1'`).Scan(&g1)
	if !errors.Is(err, sql.ErrNoRows) {
		require.NoError(t, err)
	}
	return map[string]any{"column": column, "gens": map[string]string{"g1": g1, "g2": "none"}}
}
