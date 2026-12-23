package db

import (
	"context"
	"io/fs"
	"maps"
	"strings"
	"testing"

	"github.com/hugalafutro/model-hotel/internal/alert"
)

// backupFailedMigration appends backup.failed to an operator's saved alert
// selection. Exercised directly, as 096 is; the exhaustive edge cases of the
// shared SQL shape live in TestQuotaSchemaDriftMigrationAppendsToASavedSelection
// and are not repeated.
const backupFailedMigration = "migrations/097_backup_failed_alert.sql"

func readBackupFailedMigration(t *testing.T) string {
	t.Helper()
	b, err := fs.ReadFile(embeddedMigrations, backupFailedMigration)
	if err != nil {
		t.Fatalf("read %s: %v", backupFailedMigration, err)
	}
	return string(b)
}

// otherSettings seeds a probe row the migration's WHERE would match but for
// its key filter (a fresh one, so rows an earlier run already touched cannot
// hide a broken filter), and snapshots every settings row but alert_events,
// which the migration must never touch.
func otherSettings(t *testing.T) map[string]string {
	t.Helper()
	if _, err := testPool.Exec(context.Background(),
		`INSERT INTO settings (key, value, updated_at) VALUES ('migration_097_probe', 'circuit_breaker.open', now())
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`); err != nil {
		t.Fatalf("seed probe row: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM settings WHERE key = 'migration_097_probe'`)
	})
	return readOtherSettings(t)
}

func readOtherSettings(t *testing.T) map[string]string {
	t.Helper()
	rows, err := testPool.Query(context.Background(), `SELECT key, value FROM settings WHERE key <> 'alert_events'`)
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatalf("scan settings: %v", err)
		}
		out[k] = v
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate settings: %v", err)
	}
	return out
}

func TestBackupFailedMigrationAppendsTheType(t *testing.T) {
	sql := readBackupFailedMigration(t)
	ctx := context.Background()
	str := func(s string) *string { return &s }

	cases := []struct {
		name     string
		seed     *string
		wantRow  bool
		wantCSV  string
		runTwice bool
	}{
		{name: "unset leaves no row", seed: nil, wantRow: false},
		{name: "saved selection gains it", seed: str("circuit_breaker.open"), wantRow: true, wantCSV: "circuit_breaker.open,backup.failed"},
		{name: "already present is untouched, twice", seed: str("backup.failed,fleet.conflict"), wantRow: true, wantCSV: "backup.failed,fleet.conflict", runTwice: true},
		{name: "explicitly empty selection is untouched", seed: str(""), wantRow: true, wantCSV: ""},
		{name: "a trailing comma gains no blank entry", seed: str("fleet.conflict,"), wantRow: true, wantCSV: "fleet.conflict,backup.failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seedAlertEvents(t, tc.seed)
			runs := 1
			if tc.runTwice {
				runs = 2
			}
			others := otherSettings(t)
			for range runs {
				if _, err := testPool.Exec(ctx, sql); err != nil {
					t.Fatalf("apply migration: %v", err)
				}
			}
			if after := readOtherSettings(t); !maps.Equal(after, others) {
				t.Errorf("migration changed other settings rows: %v, want %v", after, others)
			}
			got, found := readAlertEvents(t)
			if found != tc.wantRow {
				t.Fatalf("row present = %v, want %v", found, tc.wantRow)
			}
			if found && got != tc.wantCSV {
				t.Errorf("alert_events = %q, want %q", got, tc.wantCSV)
			}
		})
	}
}

// TestBackupFailedMigrationMatchesTheCatalog pins the migration to the catalog
// entry it propagates: it must exist and be DefaultOn.
func TestBackupFailedMigrationMatchesTheCatalog(t *testing.T) {
	const typ = "backup.failed"
	var found bool
	for _, e := range alert.Catalog() {
		if e.Type != typ {
			continue
		}
		found = true
		if !e.DefaultOn {
			t.Errorf("%s is not DefaultOn in the catalog, so the migration must not force it on", typ)
		}
	}
	if !found {
		t.Errorf("%s is not in alert.Catalog(); the migration would enable an unknown type", typ)
	}
	if !strings.Contains(readBackupFailedMigration(t), "'"+typ+"'") {
		t.Errorf("migration %s does not append %s", backupFailedMigration, typ)
	}
}
