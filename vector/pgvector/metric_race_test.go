package pgvector_test

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/internal/specrun"
	"go.kenn.io/kit/vector/pgvector"
)

type interceptRowQueryer struct {
	inner interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}
	before func(query string)
	after  func(query string)
}

func (q *interceptRowQueryer) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if q.before != nil {
		q.before(query)
	}
	row := q.inner.QueryRowContext(ctx, query, args...)
	if q.after != nil {
		q.after(query)
	}
	return row
}

// TestMetricLookupDuringInstall exercises SaveVectors' locked generation lookup
// on a pre-metric PostgreSQL catalog while another connection runs Install and
// creates an L2 generation at each interleaving boundary, checking each run
// against vector/spec/MetricColumn.tla with everystate conform.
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

	for _, when := range []string{"before_check", "between_check_and_read", "between_read_and_recheck", "after_read"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			name := uniqueName(t, "metric_race_"+when)
			_, err := admin.ExecContext(ctx, `CREATE SCHEMA `+name)
			require.NoError(t, err)
			t.Cleanup(func() {
				_, derr := admin.ExecContext(context.WithoutCancel(ctx), `DROP SCHEMA `+name+` CASCADE`)
				assert.NoError(t, derr)
			})
			u, err := url.Parse(dsn)
			require.NoError(t, err)
			qs := u.Query()
			qs.Set("search_path", name)
			u.RawQuery = qs.Encode()
			db, err := sql.Open("pgx", u.String())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, db.Close()) })
			_, err = db.ExecContext(ctx, `CREATE TABLE docs (id BIGINT PRIMARY KEY, body TEXT, revision INTEGER)`)
			require.NoError(t, err)
			require.NoError(t, pgvector.Install(ctx, db, schema))
			if when == "between_read_and_recheck" {
				seed, serr := pgvector.New[int64, string](ctx, db, schema)
				require.NoError(t, serr)
				require.NoError(t, seed.EnsureGeneration(ctx, "g1", vector.Generation{Model: "m", Dimensions: 3, Metric: vector.MetricCosine}, vector.StateActive))
			}
			_, err = db.ExecContext(ctx, `ALTER TABLE `+generations+` DROP COLUMN metric`)
			require.NoError(t, err)

			reader, err := pgvector.New[int64, string](ctx, db, schema)
			require.NoError(t, err)
			observe := func() map[string]any { return observePostgresCatalog(t, db, generations) }
			var trace specrun.Trace
			trace.Observe("", observe())
			upgraded := false
			runUpgrade := func() {
				if upgraded {
					return
				}
				upgraded = true
				require.NoError(t, pgvector.Install(ctx, db, schema))
				trace.Observe("AddColumn", observe())
				if when != "between_read_and_recheck" {
					writer, werr := pgvector.New[int64, string](ctx, db, schema)
					require.NoError(t, werr)
					require.NoError(t, writer.EnsureGeneration(ctx, "g1", vector.Generation{Model: "m", Dimensions: 3, Metric: vector.MetricL2}, vector.StateActive))
					trace.Observe("WriterInsert", observe())
				}
			}

			if when == "before_check" {
				runUpgrade()
			}
			var inner interface {
				QueryRowContext(context.Context, string, ...any) *sql.Row
			} = db
			lock := false
			if when != "between_read_and_recheck" {
				// Inside a transaction, PostgreSQL's AccessShareLock on the
				// first SELECT blocks concurrent ALTER TABLE until commit, so
				// between_read_and_recheck exercises autocommit lookups (like
				// PendingForGeneration) while the other schedules exercise tx lookups.
				tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
				require.NoError(t, err)
				defer func() { _ = tx.Rollback() }()
				inner = tx
				lock = true
			}

			checks, reads, lastRead := 0, 0, -1
			q := &interceptRowQueryer{
				inner: inner,
				before: func(query string) {
					if when == "between_check_and_read" && checks == 1 && !strings.Contains(query, "pg_attribute") {
						runUpgrade()
					}
					if when == "between_read_and_recheck" && reads == 1 && strings.Contains(query, "pg_attribute") {
						runUpgrade()
					}
				},
				after: func(query string) {
					if strings.Contains(query, "pg_attribute") {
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

			metric, err := reader.LookupMetricOnForTest(ctx, q, "g1", lock)
			if tx, ok := inner.(*sql.Tx); ok {
				_ = tx.Rollback()
			}
			if when == "after_read" {
				runUpgrade()
			}
			var result string
			switch when {
			case "after_read":
				require.ErrorIs(t, err, vector.ErrGenerationNotFound)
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
