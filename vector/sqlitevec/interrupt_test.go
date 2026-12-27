package sqlitevec_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/sqlitevec"
)

// Without protection, sqlite-vec usually crashes the test process here. The
// cancellation has to land in a short moment, so a single run can miss it, but
// correct code never fails.
func TestCancellationDoesNotCrashSQLiteVec(t *testing.T) {
	for _, metric := range []vector.Metric{vector.MetricCosine, vector.MetricInnerProduct} {
		db, store := setupMetricStore(t, metric)
		db.SetMaxIdleConns(0) // sqlite-vec prepares its statements once per connection.
		db.SetMaxOpenConns(1) // Wait for the rollback of a canceled call.
		vectors := []vector.ChunkVector{{Vector: vector.Vector{1, 2, 3}}}
		filtered := func(ctx context.Context) error {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			q, err := store.BuildFilteredQuery(ctx, tx, 1, vector.Vector{1, 2, 3}, sqlitevec.FilteredQuery{ResultLimit: 5})
			if err != nil {
				return err
			}
			rows, err := tx.QueryContext(ctx, q.SQL, q.Args...)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
			}
			return rows.Err()
		}
		for name, call := range map[string]func(context.Context) error{
			"save":   func(ctx context.Context) error { return store.SaveVectors(ctx, 1, 1, nil, vectors) },
			"delete": func(ctx context.Context) error { return store.DeleteVectors(ctx, 1) },
			"read":   func(ctx context.Context) error { _, err := store.ReadChunks(ctx, db, 1, 1); return err },
			"search": func(ctx context.Context) error {
				_, err := store.QueryGeneration(ctx, 1, vector.Vector{1, 2, 3}, 5)
				return err
			},
			"filtered": filtered,
		} {
			for i := range 100 {
				if name == "delete" || i == 0 {
					require.NoError(t, store.SaveVectors(t.Context(), 1, 1, nil, vectors))
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Duration(i)*8*time.Microsecond)
				_ = call(ctx)
				cancel()
			}
			require.NoError(t, call(t.Context()), "%s after cancellations", name)
		}
	}
}

// A canceled Reclaim must not break the vec0 table for later calls on the same
// connection. Like the test above, one run can miss the moment.
func TestStoreWorksAfterCanceledReclaim(t *testing.T) {
	db, store := setup(t)
	db.SetMaxOpenConns(1)
	_, err := db.ExecContext(t.Context(), `INSERT INTO messages (id, body) VALUES (1, 'a cat')`)
	require.NoError(t, err)
	for i := range 100 {
		gen := int64(i + 1)
		require.NoError(t, store.EnsureGeneration(t.Context(), gen, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateBuilding))
		require.NoError(t, store.SaveVectors(t.Context(), gen, 1, nil, []vector.ChunkVector{{Vector: vector.Vector{1, 2, 3}}}))
		require.NoError(t, store.SetGenerationState(t.Context(), gen, sqlitevec.StateRetired))

		ctx, cancel := context.WithTimeout(t.Context(), time.Duration(i)*8*time.Microsecond)
		_ = store.Reclaim(ctx, gen)
		cancel()

		require.NoError(t, store.DeleteVectors(t.Context(), 1))
		require.NoError(t, store.Reclaim(t.Context(), gen))
	}
}

func TestFillSkipsDocumentDeletedMeanwhile(t *testing.T) {
	db, store := setup(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO messages (id, body) VALUES (1, 'a cat'), (2, 'a dog')`)
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(t.Context(), 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))
	encode := topicEncoder()
	stats, err := vector.Fill(t.Context(), store, 1, func(ctx context.Context, texts []string) ([][]float32, error) {
		_, err := db.ExecContext(ctx, `DELETE FROM messages WHERE id = 1`)
		require.NoError(t, err)
		return encode(ctx, texts)
	})
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Documents)
	assert.Equal(t, 1, stats.Stale)
}

// hookKey runs hook when SQLite first reads the key.
type hookKey struct {
	id   int64
	hook *sync.Once
	do   *func()
}

func (k hookKey) Value() (driver.Value, error) {
	k.hook.Do(*k.do)
	return k.id, nil
}

func TestSaveHoldsWriteLockBeforeReading(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vec.db")
	open := func(busyMillis string) *sql.DB {
		db, err := openSQLiteTestDB(t, path+"?_journal_mode=WAL&_pragma=journal_mode(WAL)&_busy_timeout="+busyMillis+"&_pragma=busy_timeout("+busyMillis+")")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		return db
	}
	db, other := open("10000"), open("1")
	_, err := db.ExecContext(t.Context(), `CREATE TABLE messages (id INTEGER PRIMARY KEY, body TEXT, embed_gen INTEGER);
INSERT INTO messages (id, body) VALUES (1, 'a cat'); CREATE TABLE unrelated (n INTEGER)`)
	require.NoError(t, err)
	store, err := sqlitevec.New[hookKey, int64](t.Context(), db, sqlitevec.Schema{
		DocsTable: "messages", IDColumn: "id", ContentColumn: "body", EmbedGenColumn: "embed_gen", VectorsPrefix: "message_vectors",
	})
	require.NoError(t, err)
	require.NoError(t, store.EnsureGeneration(t.Context(), 1, vector.Generation{Model: "m", Dimensions: 3}, sqlitevec.StateActive))

	var otherErr error
	write := func() { _, otherErr = other.ExecContext(t.Context(), `INSERT INTO unrelated VALUES (1)`) }
	doc := hookKey{id: 1, hook: new(sync.Once), do: &write}
	require.NoError(t, store.SaveVectors(t.Context(), 1, doc, nil, []vector.ChunkVector{{Vector: vector.Vector{1, 2, 3}}}),
		"a write by another connection must not fail the save")
	assert.Error(t, otherErr, "the other write must wait for the save")
}
