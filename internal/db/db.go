// Package db provides database connection and migration management.
package db

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hugalafutro/model-hotel/internal/debuglog"
	"github.com/hugalafutro/model-hotel/internal/util"
)

//go:embed migrations/*.sql
var embeddedMigrations embed.FS

// migrationsFS is the filesystem used for reading migration files.
// It can be overridden in tests to inject errors.
var migrationsFS fs.FS

// migrationNames lists the migration filenames embedded in the binary, in the
// order fs.ReadDir returns them (lexical). Directories, non-regular entries and
// dotfiles are not migrations.
func migrationNames() ([]string, error) {
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !e.Type().IsRegular() || e.Name()[0] == '.' {
			continue
		}
		names = append(names, e.Name())
	}
	return names, nil
}

// KnownMigrations returns the list of migration filenames embedded
// in the binary. Used by the backup restore validation to compare a dump's
// schema_migrations against the app's expected set.
func KnownMigrations() []string {
	names, err := migrationNames()
	if err != nil {
		return nil
	}
	return names
}

func init() {
	migrationsFS = embeddedMigrations
}

// DB manages the PostgreSQL connection pool and migrations.
type DB struct {
	pool *pgxpool.Pool
}

// ErrMigrations marks the migration failures that are a deliberate refusal.
// One is a migration that raised its own exception rather than a statement the
// database would not take: migration 082 refuses an install whose provider
// names collide once normalized, and that has to read as a schema the operator
// has to repair, not as anything that went wrong on its own. The other is
// ErrForeignLedger.
//
// Reserved for exactly those. A pool that never connected, a statement
// timeout, a migration file that would not read and an ordinary SQL error are
// ErrMigrationFailed instead, because labelling them a refusal sends the
// operator looking for a decision nobody made.
var ErrMigrations = errors.New("migration refused")

// ErrForeignLedger marks a database whose schema_migrations table is not this
// application's. Other migration tools keep their ledger under the same name,
// so a DATABASE_URL that names another application's database reaches one.
var ErrForeignLedger = errors.New("the schema_migrations table in this database is not Model Hotel's")

// ErrMigrationFailed marks every other failure to apply the schema, so the
// caller can say "migration failed" for it rather than reporting a database it
// reached as one it could not connect to.
var ErrMigrationFailed = errors.New("failed to run migrations")

// New opens the database, runs migrations, and returns the database connection.
func New(ctx context.Context, databaseURL string, maxConns, minConns int32) (*DB, error) {
	db, err := Open(ctx, databaseURL, maxConns, minConns)
	if err != nil {
		return nil, err
	}
	if err := db.Migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Open connects to the database and waits until it answers, without touching
// the schema: nothing is written, so a caller can inspect the store (IsEmpty)
// before deciding to Migrate it.
func Open(ctx context.Context, databaseURL string, maxConns, minConns int32) (*DB, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse database URL: %w", err)
	}

	if maxConns > 0 {
		config.MaxConns = maxConns
	}
	if minConns > 0 {
		config.MinConns = minConns
	}
	config.MaxConnLifetime = 4 * time.Hour
	config.MaxConnIdleTime = 30 * time.Minute
	config.HealthCheckPeriod = 1 * time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("failed to create connection pool: %w", err)
	}

	db := &DB{pool: pool}

	// The pool is lazy, so this is the first round trip. Migrations run after
	// Open and would report a store that is merely still starting as a failed
	// migration, so the wait comes first.
	if err := db.WaitForReady(ctx, newReadyAttempts); err != nil {
		pool.Close()
		return nil, err
	}

	return db, nil
}

// Migrate applies every pending migration. The error wraps ErrMigrations when
// a migration refused and ErrMigrationFailed for any other failure. The pool
// stays open either way; the caller closes it.
func (db *DB) Migrate(ctx context.Context) error {
	if err := db.runMigrations(ctx); err != nil {
		// A migration that raised its own exception decided to refuse, and so
		// did the runner at a ledger that is not its own; anything else merely
		// failed. Only a refusal is the operator's to resolve.
		if IsRaisedException(err) || errors.Is(err, ErrForeignLedger) {
			return fmt.Errorf("%w: %w", ErrMigrations, err)
		}
		return fmt.Errorf("%w: %w", ErrMigrationFailed, err)
	}
	return nil
}

// IsEmpty reports whether no migration has ever been applied here: the
// schema_migrations ledger is missing, or it holds no row (a first migration
// that failed leaves the table behind with nothing in it). Two queries, because
// SQL cannot name a table that may not exist. The name resolves through
// search_path, as the migration runner's does.
func (db *DB) IsEmpty(ctx context.Context) (bool, error) {
	var hasLedger bool
	if err := db.pool.QueryRow(ctx, `SELECT to_regclass('schema_migrations') IS NOT NULL`).Scan(&hasLedger); err != nil {
		return false, fmt.Errorf("failed to look for schema_migrations: %w", err)
	}
	if !hasLedger {
		return true, nil
	}
	var hasRows bool
	if err := db.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations)`).Scan(&hasRows); err != nil {
		return false, fmt.Errorf("failed to count schema_migrations: %w", err)
	}
	return !hasRows, nil
}

// Close closes the database connection pool.
func (db *DB) Close() {
	if db.pool != nil {
		db.pool.Close()
	}
}

// Pool returns the underlying pgx connection pool.
func (db *DB) Pool() *pgxpool.Pool {
	return db.pool
}

// Begin starts a new database transaction.
func (db *DB) Begin(ctx context.Context) (pgx.Tx, error) {
	return db.pool.Begin(ctx)
}

// checkLedger refuses a schema_migrations table that is not Model Hotel's,
// before anything is written. Left alone, the runner adds its checksum column
// to another application's ledger, and where that ledger happens to have a name
// column it builds every Model Hotel table next to that application's own. The
// ledger is Model Hotel's when it has a name column and either holds no row and
// stands alone in its schema (a first migration that failed), or holds the row
// of the first migration next to the providers table that migration creates. A
// database with no ledger at all must hold no table either: the runner would
// build Model Hotel's tables next to another application's. A
// row with a migration's file name alone proves nothing: 001_init.sql is a name
// other applications use too. The name resolves through search_path, as the
// runner's does.
func (db *DB) checkLedger(ctx context.Context, names []string) error {
	// alone: no other table, view, materialized view, foreign table or sequence in the
	// schema the ledger is in, or would be created in (the ledger's own id sequence aside).
	// built: the providers table is an ordinary table next to the ledger and has the
	// two key columns the first migration gives it; the bare name is one others use.
	var hasLedger, hasName, alone, built bool
	if err := db.pool.QueryRow(ctx, `
		WITH l AS (
			SELECT c.oid, c.relnamespace FROM pg_class c WHERE c.oid = to_regclass('schema_migrations')
		), ns AS (
			SELECT COALESCE((SELECT relnamespace FROM l), to_regnamespace(current_schema())) AS oid
		)
		SELECT EXISTS (SELECT 1 FROM l),
			EXISTS (
				SELECT 1 FROM pg_attribute, l
				WHERE attrelid = l.oid AND attname = 'name' AND NOT attisdropped
			),
			NOT EXISTS (
				SELECT 1 FROM pg_class c, ns
				WHERE c.relnamespace = ns.oid AND c.relkind IN ('r', 'p', 'v', 'm', 'f', 'S')
					AND c.oid IS DISTINCT FROM (SELECT oid FROM l)
					AND NOT EXISTS (
						SELECT 1 FROM pg_depend d
						WHERE d.objid = c.oid AND d.refobjid = (SELECT oid FROM l) AND d.deptype IN ('a', 'i')
					)
			),
			(
				SELECT count(*) = 2 FROM pg_class c, ns, pg_attribute a
				WHERE c.relnamespace = ns.oid AND c.relkind = 'r' AND c.relname = 'providers'
					AND a.attrelid = c.oid AND a.attname IN ('encrypted_key', 'key_nonce') AND NOT a.attisdropped
			)
	`).Scan(&hasLedger, &hasName, &alone, &built); err != nil {
		return fmt.Errorf("failed to look for schema_migrations: %w", err)
	}
	ours := alone // no ledger yet: nothing else may be here
	if hasLedger {
		ours = false
		if hasName {
			var rows, first bool
			if err := db.pool.QueryRow(ctx, `
				SELECT EXISTS (SELECT 1 FROM schema_migrations),
					EXISTS (SELECT 1 FROM schema_migrations WHERE name::text = $1)
			`, names[0]).Scan(&rows, &first); err != nil {
				return fmt.Errorf("failed to read schema_migrations: %w", err)
			}
			ours = (rows && first && built) || (!rows && alone)
		}
	}
	if !ours {
		return fmt.Errorf("%w: it does not hold this application's first migration next to its tables, or tables of something else stand in a database Model Hotel has not set up, so the database belongs to something else (check the database that DATABASE_URL or POSTGRES_DB names)", ErrForeignLedger)
	}
	return nil
}

func (db *DB) runMigrations(ctx context.Context) error {
	names, err := migrationNames()
	if err != nil {
		return fmt.Errorf("failed to read migrations directory: %w", err)
	}
	if err := db.checkLedger(ctx, names); err != nil {
		return err
	}

	// The ledger is created once, outside the per-migration transactions:
	// CREATE TABLE IF NOT EXISTS is idempotent, and asking every migration
	// whether it exists cost one round trip per file at every startup.
	if _, err := db.pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			id SERIAL PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			applied_at TIMESTAMPTZ DEFAULT now(),
			checksum TEXT
		)
	`); err != nil {
		return fmt.Errorf("failed to create schema_migrations table: %w", err)
	}
	// A ledger created before the checksum column existed, or restored from a
	// dump of one, gets the column here rather than from a numbered migration:
	// the ledger has to be complete before any migration runs. Probed before it
	// is added, because ALTER TABLE takes an exclusive lock before it finds the
	// column already there, and a start during a running backup would wait on
	// the dump.
	var hasChecksum bool
	if err := db.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = 'schema_migrations' AND column_name = 'checksum'
		)
	`).Scan(&hasChecksum); err != nil {
		return fmt.Errorf("failed to inspect schema_migrations: %w", err)
	}
	if !hasChecksum {
		if _, err := db.pool.Exec(ctx, `ALTER TABLE schema_migrations ADD COLUMN IF NOT EXISTS checksum TEXT`); err != nil {
			return fmt.Errorf("failed to add schema_migrations.checksum: %w", err)
		}
	}

	var applied, skipped int

	for _, filename := range names {
		migrationPath := "migrations/" + filename
		content, err := fs.ReadFile(migrationsFS, migrationPath)
		if err != nil {
			return fmt.Errorf("failed to read migration %s: %w", filename, err)
		}

		newlyApplied, err := db.runMigration(ctx, filename, string(content))
		if err != nil {
			return fmt.Errorf("failed to run migration %s: %w", filename, err)
		}
		if newlyApplied {
			applied++
		} else {
			skipped++
		}
	}

	switch {
	case applied > 0 && skipped > 0:
		debuglog.Info("db: Migrations complete", "applied", applied, "skipped", skipped)
	case applied > 0:
		debuglog.Info("db: Migrations complete", "applied", applied)
	case skipped > 0:
		debuglog.Info("db: Migrations already applied", "count", skipped)
	}

	return nil
}

func (db *DB) runMigration(ctx context.Context, name, sql string) (bool, error) {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// The hex SHA-256 of the file's text is the form schema_migrations.checksum
	// stores.
	checksum := util.SHA256Hex(sql)

	// A row means applied; its checksum says which text was applied. NULL is a
	// row written before checksums were recorded and adopts the current file
	// silently, since there is nothing to compare it against.
	var stored *string
	err = tx.QueryRow(ctx, `SELECT checksum FROM schema_migrations WHERE name = $1`, name).Scan(&stored)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return false, fmt.Errorf("failed to check migration status: %w", err)
	default:
		return false, verifyAppliedMigration(ctx, tx, name, stored, checksum)
	}

	debuglog.Info("db: Applying migration", "name", name)

	if _, err := tx.Exec(ctx, sql); err != nil {
		return false, fmt.Errorf("failed to execute migration SQL: %w", err)
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO schema_migrations (name, checksum) VALUES ($1, $2)
	`, name, checksum)
	if err != nil {
		return false, fmt.Errorf("failed to record migration: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("failed to commit migration: %w", err)
	}

	debuglog.Info("db: Successfully applied migration", "name", name)
	return true, nil
}

// verifyAppliedMigration handles a migration the ledger already holds. The
// stored checksum stays what was applied: when the file's text no longer
// matches it, every start warns and none re-runs it, since the database holds
// the old text's effect and only a new migration can change that. Restoring
// the file is what ends the warning. A NULL checksum, recorded before
// checksums existed, adopts the current text without a warning.
func verifyAppliedMigration(ctx context.Context, tx pgx.Tx, name string, stored *string, checksum string) error {
	switch {
	case stored == nil:
	case *stored == checksum:
		debuglog.Debug("db: Migration already applied, skipping", "name", name)
		return nil
	default:
		debuglog.Warn("db: migration file changed after it was applied; the database holds the effect of the old text and this start does not re-run it", "name", name, "applied_checksum", *stored, "file_checksum", checksum)
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE schema_migrations SET checksum = $2 WHERE name = $1`, name, checksum); err != nil {
		return fmt.Errorf("failed to record migration checksum: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit migration checksum: %w", err)
	}
	debuglog.Debug("db: Migration already applied, checksum recorded", "name", name)
	return nil
}

// waitForReadyInterval is the time between readiness check attempts.
// Can be reduced in tests for faster execution.
var waitForReadyInterval = 2 * time.Second

// newReadyAttempts is how many pings New spends waiting for the store before
// it runs migrations: a minute at the default interval.
var newReadyAttempts = 30

// WaitForReady polls the database until it responds or maxAttempts is reached.
func (db *DB) WaitForReady(ctx context.Context, maxAttempts int) error {
	for i := range maxAttempts {
		err := db.pool.Ping(ctx)
		if err == nil {
			return nil
		}

		debuglog.Info("db: Database not ready", "attempt", i+1, "max", maxAttempts, "error", err)
		if err := util.SleepContext(ctx, waitForReadyInterval); err != nil {
			return err
		}
	}

	debuglog.Error("db: database not ready, giving up", "attempts", maxAttempts)
	return fmt.Errorf("database not ready after %d attempts", maxAttempts)
}
