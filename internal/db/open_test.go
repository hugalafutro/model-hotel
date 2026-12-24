package db

import (
	"context"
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
