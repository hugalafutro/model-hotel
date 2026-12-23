package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hugalafutro/model-hotel/internal/util"
)

// getTestPool creates a pgxpool.Pool for testing, skipping if unavailable
func getTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if apiTestDBURL == "" {
		t.Fatal("test database not available")
	}
	pool, err := pgxpool.New(context.Background(), apiTestDBURL)
	if err != nil {
		t.Fatalf("failed to create pool: %v", err)
	}
	t.Cleanup(func() { pool.Close() })
	return pool
}

// TestCollect_InvalidSince tests that collect returns an error for invalid since parameter
func TestCollect_InvalidSince(t *testing.T) {
	pool := getTestPool(t)
	sysHandler := NewSystemHandler(pool, nil)
	ctx := context.Background()

	// Invalid since format should return an error
	stats, err := sysHandler.collect(ctx, "not-a-date")
	if err == nil {
		t.Error("Expected error for invalid since format, got nil")
	}
	if stats != nil {
		t.Error("Expected nil stats on error")
	}

	// Partial date format should also return an error
	stats, err = sysHandler.collect(ctx, "2024-01-01")
	if err == nil {
		t.Error("Expected error for partial date format, got nil")
	}
	if stats != nil {
		t.Error("Expected nil stats on error")
	}
}

// TestCollect_EmptySinceWithTimeout tests that collect with empty since returns
// stats within a reasonable time. Uses a context timeout to avoid Docker hangs.
func TestCollect_EmptySinceWithTimeout(t *testing.T) {
	pool := getTestPool(t)
	sysHandler := NewSystemHandler(pool, nil)
	// Mock Docker stats to avoid real Docker API calls that spawn persistent
	// HTTP transport goroutines and hang the test process.
	sysHandler.dockerStatsCollector = func(filter util.ContainerFilter) util.AggregatedDockerStats {
		return util.AggregatedDockerStats{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	stats, err := sysHandler.collect(ctx, "")
	if err != nil {
		t.Fatalf("collect with empty since failed: %v", err)
	}
	// Read right after collect: background processes (checkpointer, walwriter
	// and the like) are several rows, so the client-only count stays below
	// the total on a shared server.
	var totalBackends int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity").Scan(&totalBackends); err != nil {
		t.Fatalf("read pg_stat_activity: %v", err)
	}
	if stats == nil {
		t.Fatal("Expected non-nil stats")
	}

	// Verify AppStats structure
	if stats.App.Goroutines <= 0 {
		t.Error("Expected goroutines > 0")
	}
	if stats.App.UptimeSeconds < 0 {
		t.Error("Expected uptime_seconds >= 0")
	}
	if stats.App.Procs <= 0 {
		t.Error("Expected procs > 0")
	}

	// The server version comes from server_version_num, and the connection
	// count includes at least this pool's own client session.
	var versionNum int
	if err := pool.QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&versionNum); err != nil {
		t.Fatalf("read server_version_num: %v", err)
	}
	if stats.DB.ServerVersionNum != versionNum || stats.DB.ServerVersion != formatServerVersion(versionNum) {
		t.Errorf("server version = %q / %d, want %q / %d", stats.DB.ServerVersion, stats.DB.ServerVersionNum, formatServerVersion(versionNum), versionNum)
	}
	if stats.DB.Connections < 1 {
		t.Errorf("connections = %d, want at least this pool's session", stats.DB.Connections)
	}
	if stats.DB.Connections >= totalBackends {
		t.Errorf("connections = %d, want fewer than the %d rows of pg_stat_activity (client backends only)", stats.DB.Connections, totalBackends)
	}
}

// TestFormatServerVersion pins the "MAJOR.MINOR" form built from
// server_version_num, and that an unknown version stays empty so the JSON
// field is omitted.
func TestFormatServerVersion(t *testing.T) {
	for num, want := range map[int]string{180007: "18.7", 160015: "16.15", 170000: "17.0", 0: "", -1: ""} {
		if got := formatServerVersion(num); got != want {
			t.Errorf("formatServerVersion(%d) = %q, want %q", num, got, want)
		}
	}
	raw, err := json.Marshal(DBStats{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "server_version") {
		t.Errorf("an unknown server version must be omitted, got %s", raw)
	}
}
