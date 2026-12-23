package pgvector

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/kit/search/postgres"
)

// Install creates the managed catalog using the owner role. Several processes
// may call it at once.
func Install(ctx context.Context, db *sql.DB, schema Schema) error {
	if err := schema.validate(); err != nil {
		return err
	}
	if db == nil {
		return errors.New("db is nil")
	}
	_, createErr := db.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS vector`)
	_, err := extensionSchema(ctx, db, schema.SharedChunks)
	if err != nil {
		return errors.Join(err, createErr)
	}
	var keyType, revType string
	columnType := func(column string, dst *string) error {
		return db.QueryRowContext(ctx, `SELECT format_type(a.atttypid,a.atttypmod) FROM pg_attribute a WHERE a.attrelid=to_regclass($1) AND a.attname=$2 AND a.attnum>0 AND NOT a.attisdropped`, postgres.QuoteIdentifier(schema.DocsTable), column).Scan(dst)
	}
	if err := columnType(schema.IDColumn, &keyType); err != nil {
		return fmt.Errorf("document key type: %w", err)
	}
	if err := columnType(schema.RevisionColumn, &revType); err != nil {
		return fmt.Errorf("revision type: %w", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("install vector catalog: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// IF NOT EXISTS does not protect against another session creating the same table.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "kit.pgvector.install:"+schema.Prefix); err != nil {
		return fmt.Errorf("lock vector catalog: %w", err)
	}
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (id BIGSERIAL PRIMARY KEY, gen_key TEXT UNIQUE NOT NULL, fingerprint TEXT NOT NULL, dimension INTEGER NOT NULL, state TEXT NOT NULL, metric TEXT);
ALTER TABLE %[1]s ADD COLUMN IF NOT EXISTS metric TEXT;
CREATE TABLE IF NOT EXISTS %[2]s (generation_id BIGINT NOT NULL, doc_key %s NOT NULL REFERENCES %s(%s) ON DELETE CASCADE, revision %s, PRIMARY KEY(generation_id,doc_key))`, postgres.QuoteIdentifier(schema.Prefix+"_generations"), postgres.QuoteIdentifier(schema.Prefix+"_stamps"), keyType, postgres.QuoteIdentifier(schema.DocsTable), postgres.QuoteIdentifier(schema.IDColumn), revType))
	if err != nil {
		return fmt.Errorf("install vector catalog: %w", err)
	}
	if err := checkCatalog(ctx, tx, schema); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`CREATE INDEX IF NOT EXISTS %s ON %s (doc_key)`, postgres.QuoteIdentifier(schema.Prefix+"_stamps_by_doc"), postgres.QuoteIdentifier(schema.Prefix+"_stamps")))
	if err != nil {
		return fmt.Errorf("index vector stamps: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("install vector catalog: %w", err)
	}
	return nil
}
