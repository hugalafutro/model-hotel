package main

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hugalafutro/model-hotel/internal/config"
	"github.com/hugalafutro/model-hotel/internal/db"
	"github.com/hugalafutro/model-hotel/internal/logtest"
)

// TestCheckEmptyDatabase covers every combination of the guard's inputs: only
// a used instance reaching an empty database is refused, the override lets that
// one case through with a single warning, and no other case logs anything.
func TestCheckEmptyDatabase(t *testing.T) {
	const dataDir = "/data/somewhere"
	const warnMsg = "startup: ALLOW_EMPTY_DATABASE is set, so an empty database is being set up although DATA_DIR shows this instance was used before; remove the variable after this start and recreate the container (docker compose up -d), because a plain restart keeps the old value"

	for _, tc := range []struct {
		name                     string
		usedBefore, empty, allow bool
		wantRefuse, wantWarn     bool
	}{
		{name: "fresh install", empty: true},
		{name: "fresh install with override", empty: true, allow: true},
		{name: "new token file, migrated database"},
		{name: "new token file, migrated database, override", allow: true},
		{name: "restart of a used instance", usedBefore: true},
		{name: "restart of a used instance, override", usedBefore: true, allow: true},
		{name: "used instance, empty database", usedBefore: true, empty: true, wantRefuse: true},
		{name: "used instance, empty database, override", usedBefore: true, empty: true, allow: true, wantWarn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := logtest.Capture(t)
			err := checkEmptyDatabase(dataDir, tc.usedBefore, tc.empty, tc.allow)

			if tc.wantRefuse {
				if err == nil {
					t.Fatal("expected a refusal, got nil")
				}
				msg := err.Error()
				for _, want := range []string{"ALLOW_EMPTY_DATABASE", dataDir, "DATABASE_URL", "half done", "Upgrading-PostgreSQL"} {
					if !strings.Contains(msg, want) {
						t.Errorf("refusal does not mention %q: %s", want, msg)
					}
				}
				if strings.Contains(msg, "\u2014") {
					t.Errorf("refusal contains an em dash: %s", msg)
				}
			} else if err != nil {
				t.Fatalf("expected nil, got %v", err)
			}

			if !tc.wantWarn {
				if recs := logs.Records(); len(recs) != 0 {
					t.Fatalf("expected no log lines, got %+v", recs)
				}
				return
			}
			rec, ok := logs.Find(warnMsg)
			if !ok || len(logs.Records()) != 1 || rec.Level != slog.LevelWarn || rec.Attrs["data_dir"] != dataDir {
				t.Fatalf("expected one warning naming the data directory, got %+v", logs.Records())
			}
		})
	}
}

// TestOpenDatabase runs the startup database sequence against a scratch
// database: a used data directory that reaches an empty database is refused
// and nothing is written to it, the override then migrates it, a data
// directory with no token file starts without the override, and the connect
// and token-file failures are reported with their own messages.
func TestOpenDatabase(t *testing.T) {
	ctx := context.Background()
	url, err := db.SetupTestDB("cmdserver_open")
	if err != nil {
		t.Fatalf("failed to setup test DB: %v", err)
	}
	defer db.CleanupTestDB("cmdserver_open")

	usedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(usedDir, "admin-token"), []byte("sha256:abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{DatabaseURL: url, DataDir: usedDir, DBMaxConns: 2, DBMinConns: 1}

	logtest.Capture(t)
	if d, msg, err := openDatabase(ctx, cfg); err == nil || d != nil || msg != "startup: empty database refused" {
		t.Fatalf("openDatabase(used, empty) = %v, %q, %v; want a refusal", d, msg, err)
	}
	probe, err := db.Open(ctx, url, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	var hasLedger bool
	if err := probe.Pool().QueryRow(ctx, `SELECT to_regclass('schema_migrations') IS NOT NULL`).Scan(&hasLedger); err != nil {
		t.Fatal(err)
	}
	probe.Close()
	if hasLedger {
		t.Fatal("a refused start created schema_migrations")
	}

	cfg.AllowEmptyDatabase = true
	assertOpened(t, cfg)

	// A data directory with no token file starts without the override, and
	// openDatabase leaves the token file for admin.New to create.
	cfg.AllowEmptyDatabase = false
	cfg.DataDir = t.TempDir()
	assertOpened(t, cfg)
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "admin-token")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("openDatabase must not create the admin-token file, stat err = %v", err)
	}

	bad := *cfg
	bad.DatabaseURL = "invalid://url"
	if _, msg, err := openDatabase(ctx, &bad); err == nil || msg != "startup: failed to connect to database" {
		t.Fatalf("openDatabase(bad URL) = %q, %v; want a connect failure", msg, err)
	}

	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	bad = *cfg
	bad.DataDir = notDir
	if _, msg, err := openDatabase(ctx, &bad); err == nil || msg != "startup: failed to check the admin token file" {
		t.Fatalf("openDatabase(data dir is a file) = %q, %v; want a token-file failure", msg, err)
	}
}

// TestOpenDatabaseFreshInstall runs a fresh install (no token file, empty
// database, no override) through openDatabase: it must start and migrate, so
// the real usedBefore value has to reach the guard.
func TestOpenDatabaseFreshInstall(t *testing.T) {
	url, err := db.SetupTestDB("cmdserver_fresh")
	if err != nil {
		t.Fatalf("failed to setup test DB: %v", err)
	}
	defer db.CleanupTestDB("cmdserver_fresh")

	logtest.Capture(t)
	assertOpened(t, &config.Config{DatabaseURL: url, DataDir: t.TempDir(), DBMaxConns: 2, DBMinConns: 1})
}

func assertOpened(t *testing.T, cfg *config.Config) {
	t.Helper()
	d, msg, err := openDatabase(context.Background(), cfg)
	if err != nil {
		t.Fatalf("openDatabase: %s: %v", msg, err)
	}
	defer d.Close()
	empty, err := d.IsEmpty(context.Background())
	if err != nil || empty {
		t.Fatalf("IsEmpty after openDatabase = %v, %v; want migrated", empty, err)
	}
}
