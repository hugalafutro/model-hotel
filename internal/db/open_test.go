package db

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestOpenIsEmptyMigrate walks a scratch database through the three states the
// startup guard tells apart: no ledger after Open (which must not create one),
// a ledger with no rows (a first migration that failed), and a migrated store.
func TestOpenIsEmptyMigrate(t *testing.T) {
	ctx := context.Background()
	url, err := SetupTestDB("db_isempty")
	if err != nil {
		t.Fatalf("failed to setup test DB: %v", err)
	}
	defer CleanupTestDB("db_isempty")

	d, err := Open(ctx, url, 2, 1)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	var hasLedger bool
	if err := d.Pool().QueryRow(ctx, `SELECT to_regclass('schema_migrations') IS NOT NULL`).Scan(&hasLedger); err != nil {
		t.Fatal(err)
	}
	if hasLedger {
		t.Fatal("Open created schema_migrations; it must not write to the database")
	}
	assertEmpty(t, d, true, "no schema_migrations table")

	if _, err := d.Pool().Exec(ctx, `
		CREATE TABLE schema_migrations (
			id SERIAL PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			applied_at TIMESTAMPTZ DEFAULT now(),
			checksum TEXT
		)`); err != nil {
		t.Fatal(err)
	}
	assertEmpty(t, d, true, "schema_migrations with zero rows")

	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	assertEmpty(t, d, false, "after Migrate")
}

// TestNewMigrates checks that New still applies the schema: the package's
// shared database, opened with New in TestMain, is not empty.
func TestNewMigrates(t *testing.T) {
	assertEmpty(t, testDB, false, "database opened with New")
}

func assertEmpty(t *testing.T, d *DB, want bool, state string) {
	t.Helper()
	got, err := d.IsEmpty(context.Background())
	if err != nil {
		t.Fatalf("IsEmpty (%s): %v", state, err)
	}
	if got != want {
		t.Fatalf("IsEmpty (%s) = %v, want %v", state, got, want)
	}
}

// TestIsEmptyQueryErrors checks that a query that fails is an error and never
// reads as an empty database: the startup guard would otherwise refuse, or with
// its override set up from scratch, a store it merely could not read.
func TestIsEmptyQueryErrors(t *testing.T) {
	ctx := context.Background()
	url, err := SetupTestDB("db_isempty_errors")
	if err != nil {
		t.Fatalf("failed to setup test DB: %v", err)
	}
	defer CleanupTestDB("db_isempty_errors")

	d, err := Open(ctx, url, 2, 1)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if empty, err := d.IsEmpty(cancelled); err == nil || empty {
		t.Fatalf("IsEmpty on a cancelled context = %v, %v; want false and an error", empty, err)
	}

	// A ledger that exists but cannot be read: the first query finds it, the
	// second one fails.
	for _, stmt := range []string{
		`CREATE FUNCTION unreadable_ledger() RETURNS SETOF int LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'unreadable'; END $$`,
		`CREATE VIEW schema_migrations AS SELECT * FROM unreadable_ledger()`,
	} {
		if _, err := d.Pool().Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if empty, err := d.IsEmpty(ctx); err == nil || empty {
		t.Fatalf("IsEmpty with an unreadable ledger = %v, %v; want false and an error", empty, err)
	}
}

// TestMigrateRefusesForeignLedger checks that a schema_migrations table of
// another application stops the runner before it writes anything: no checksum
// column added to that ledger, no Model Hotel table built next to it.
func TestMigrateRefusesForeignLedger(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		setup []string
	}{
		{"another tool's layout", []string{
			`CREATE TABLE schema_migrations (version bigint PRIMARY KEY, dirty boolean NOT NULL)`,
			`INSERT INTO schema_migrations VALUES (20240101120000, false)`,
		}},
		{"another tool's layout, no rows", []string{
			`CREATE TABLE schema_migrations (version bigint PRIMARY KEY, dirty boolean NOT NULL)`,
		}},
		{"the same layout, none of these migrations", []string{
			`CREATE TABLE schema_migrations (id SERIAL PRIMARY KEY, name TEXT NOT NULL UNIQUE)`,
			`INSERT INTO schema_migrations (name) VALUES ('001_create_invoices.sql')`,
		}},
		{"the first migration's file name, another application's tables", []string{
			`CREATE TABLE schema_migrations (id SERIAL PRIMARY KEY, name TEXT NOT NULL UNIQUE)`,
			`CREATE TABLE invoices (id bigint PRIMARY KEY)`,
			`INSERT INTO schema_migrations (name) VALUES ('001_init.sql')`,
		}},
		{"a later migration's file name only", []string{
			`CREATE TABLE schema_migrations (id SERIAL PRIMARY KEY, name TEXT NOT NULL UNIQUE)`,
			`INSERT INTO schema_migrations (name) VALUES ('004_virtual_keys.sql')`,
		}},
		{"an empty ledger next to another application's tables", []string{
			`CREATE TABLE schema_migrations (id SERIAL PRIMARY KEY, name TEXT NOT NULL UNIQUE)`,
			`CREATE TABLE invoices (id bigint PRIMARY KEY)`,
		}},
		{"the first migration's row next to another application's providers table", []string{
			`CREATE TABLE schema_migrations (id SERIAL PRIMARY KEY, name TEXT NOT NULL UNIQUE)`,
			`CREATE TABLE providers (id bigint PRIMARY KEY, name text)`,
			`INSERT INTO schema_migrations (name) VALUES ('001_init.sql')`,
		}},
		{"no ledger, another application's tables", []string{
			`CREATE TABLE invoices (id bigint PRIMARY KEY)`,
		}},
		{"the first migration's row next to a view named providers", []string{
			`CREATE TABLE schema_migrations (id SERIAL PRIMARY KEY, name TEXT NOT NULL UNIQUE)`,
			`CREATE TABLE invoices (id bigint PRIMARY KEY)`,
			`CREATE VIEW providers AS SELECT id FROM invoices`,
			`INSERT INTO schema_migrations (name) VALUES ('001_init.sql')`,
		}},
		{"no ledger, a materialized view", []string{
			`CREATE MATERIALIZED VIEW totals AS SELECT 1 AS n`,
		}},
		{"no ledger, a view", []string{
			`CREATE VIEW totals AS SELECT 1 AS n`,
		}},
		{"no ledger, a sequence", []string{
			`CREATE SEQUENCE invoice_numbers`,
		}},
		{"an empty ledger next to a sequence of another application", []string{
			`CREATE TABLE schema_migrations (id SERIAL PRIMARY KEY, name TEXT NOT NULL UNIQUE)`,
			`CREATE SEQUENCE invoice_numbers`,
		}},
		{"a name column of another type", []string{
			`CREATE TABLE schema_migrations (name integer PRIMARY KEY)`,
			`INSERT INTO schema_migrations VALUES (1)`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, err := SetupTestDB("db_foreign_ledger")
			if err != nil {
				t.Fatalf("failed to setup test DB: %v", err)
			}
			defer CleanupTestDB("db_foreign_ledger")
			d, err := Open(ctx, url, 2, 1)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer d.Close()
			for _, stmt := range tc.setup {
				if _, err := d.Pool().Exec(ctx, stmt); err != nil {
					t.Fatal(err)
				}
			}

			err = d.Migrate(ctx)
			if !errors.Is(err, ErrForeignLedger) || !errors.Is(err, ErrMigrations) {
				t.Fatalf("Migrate = %v, want a refusal that wraps ErrForeignLedger and ErrMigrations", err)
			}
			var checksumAdded, tableBuilt bool
			if err := d.Pool().QueryRow(ctx, `
				SELECT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = to_regclass('schema_migrations') AND attname = 'checksum'),
					to_regclass('models') IS NOT NULL
			`).Scan(&checksumAdded, &tableBuilt); err != nil {
				t.Fatal(err)
			}
			if checksumAdded || tableBuilt {
				t.Fatalf("the refused run wrote to the database: checksum column added = %v, models table built = %v", checksumAdded, tableBuilt)
			}
		})
	}
}

// TestMigrateAcceptsOwnEmptyLedger checks the one empty ledger that is Model
// Hotel's: the table and its own id sequence, left by a first migration that
// failed, with nothing else in the schema.
func TestMigrateAcceptsOwnEmptyLedger(t *testing.T) {
	ctx := context.Background()
	url, err := SetupTestDB("db_own_empty_ledger")
	if err != nil {
		t.Fatalf("failed to setup test DB: %v", err)
	}
	defer CleanupTestDB("db_own_empty_ledger")
	d, err := Open(ctx, url, 2, 1)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()
	if _, err := d.Pool().Exec(ctx, `CREATE TABLE schema_migrations (id SERIAL PRIMARY KEY, name TEXT NOT NULL UNIQUE, applied_at TIMESTAMPTZ DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("Migrate on the ledger of a failed first migration: %v", err)
	}
}

// TestMigrateLedgerQueryErrors checks that a ledger the runner cannot inspect
// is a failure, not a refusal and not a go-ahead.
func TestMigrateLedgerQueryErrors(t *testing.T) {
	ctx := context.Background()
	url, err := SetupTestDB("db_ledger_errors")
	if err != nil {
		t.Fatalf("failed to setup test DB: %v", err)
	}
	defer CleanupTestDB("db_ledger_errors")
	d, err := Open(ctx, url, 2, 1)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := d.Migrate(cancelled); !errors.Is(err, ErrMigrationFailed) || !strings.Contains(err.Error(), "failed to look for schema_migrations") {
		t.Fatalf("Migrate on a cancelled context = %v, want ErrMigrationFailed from the first ledger query", err)
	}

	// A ledger with a name column that cannot be read: the first query finds
	// it, the second one fails.
	for _, stmt := range []string{
		`CREATE FUNCTION unreadable_ledger() RETURNS TABLE (name text) LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'unreadable' USING ERRCODE = 'data_exception'; END $$`,
		`CREATE VIEW schema_migrations AS SELECT * FROM unreadable_ledger()`,
	} {
		if _, err := d.Pool().Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Migrate(ctx); !errors.Is(err, ErrMigrationFailed) || !strings.Contains(err.Error(), "failed to read schema_migrations") {
		t.Fatalf("Migrate with an unreadable ledger = %v, want ErrMigrationFailed from the second ledger query", err)
	}
}
