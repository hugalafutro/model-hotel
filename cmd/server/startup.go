package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hugalafutro/model-hotel/internal/admin"
	"github.com/hugalafutro/model-hotel/internal/api"
	"github.com/hugalafutro/model-hotel/internal/auth"
	"github.com/hugalafutro/model-hotel/internal/config"
	"github.com/hugalafutro/model-hotel/internal/db"
	"github.com/hugalafutro/model-hotel/internal/debuglog"
	"github.com/hugalafutro/model-hotel/internal/events"
	"github.com/hugalafutro/model-hotel/internal/failover"
	"github.com/hugalafutro/model-hotel/internal/model"
	"github.com/hugalafutro/model-hotel/internal/otelexport"
	"github.com/hugalafutro/model-hotel/internal/provider"
	"github.com/hugalafutro/model-hotel/internal/settings"
	"github.com/hugalafutro/model-hotel/internal/util"
)

// initAppLogging routes slog output through the app log pipeline so debuglog
// calls reach the ring buffer and database (not just os.Stdout). When OTLP log
// export is enabled (OTEL_EXPORTER_OTLP_ENDPOINT), fan out to it too so the
// same structured records are pushed to an OpenTelemetry collector. Returns
// the OTLP shutdown hook, nil when export is not enabled.
func initAppLogging(ctx context.Context) func(context.Context) error {
	appLogHandler := api.NewAppSlogHandler(debuglog.Level())
	var otelLogShutdown func(context.Context) error
	if otelexport.LogsEnabled() {
		otelHandler, shutdown, oerr := otelexport.NewSlogHandler(ctx, "model-hotel", debuglog.Level())
		if oerr != nil {
			debuglog.Error("otel: OTLP log export init failed; continuing without it", "error", oerr)
		} else {
			appLogHandler = debuglog.NewFanout(appLogHandler, otelHandler)
			otelLogShutdown = shutdown
		}
	}
	debuglog.SetHandler(appLogHandler)
	// Logged after SetHandler installs the fan-out, so the confirmation itself
	// is also exported to the OTLP collector.
	if otelLogShutdown != nil {
		debuglog.Info("otel: OTLP log export enabled")
	}
	return otelLogShutdown
}

// cleanupInterruptedRequests marks request logs left in "pending" or
// "streaming" state by a previous server crash, restart, or unhandled error as
// failed. serverStartTime is captured before the DB is ready, so only rows that
// predate this process are reclaimed and a long-running live streaming request
// is never touched.
func cleanupInterruptedRequests(pool *pgxpool.Pool, serverStartTime time.Time) {
	tag, err := pool.Exec(context.Background(), `
		UPDATE request_logs
		SET state = 'failed', error_kind = 'internal', error_message = 'request interrupted (server restart)'
		WHERE state IN ('pending', 'streaming')
		  AND created_at < $1`, serverStartTime)
	if err == nil && tag.RowsAffected() > 0 {
		debuglog.Info("startup: stale log cleanup", "rows", tag.RowsAffected())
		events.Publish(events.Event{
			Type:     "logs.stale_startup",
			Severity: "warning",
			Message:  fmt.Sprintf("Server restart interrupted %d pending %s", tag.RowsAffected(), util.Plural(int(tag.RowsAffected()), "request", "requests")),
			Metadata: map[string]any{"count": tag.RowsAffected()},
		})
	} else if err != nil {
		debuglog.Error("startup: stale log cleanup failed", "error", err)
	}
}

// warmCaches pre-warms caches synchronously before connections are accepted.
// Provider, model, and failover lookups are fast (simple SELECT queries), but
// key warming (Argon2id) takes ~150ms per provider, for a total under 1s for a
// handful of providers. It spares the first request the cold-cache penalty of
// ~170ms+ across the failover, model, provider, and key-decryption queries.
func warmCaches(deps discoveryDeps, settingsRepo *settings.Repository) {
	ctx := context.Background()

	// Marks are taken before each List: a goroutine already running (the
	// backup scheduler, the models.dev retry) can write and flush during the
	// List, and the warm must not install the rows listed before that write.
	providerMark := provider.CacheGen()
	providers, err := deps.providerRepo.List(ctx)
	if err != nil {
		debuglog.Error("cache: warm failed to list providers", "error", err)
	} else {
		enabledProviders := make([]*provider.Provider, 0, len(providers))
		for _, p := range providers {
			if !p.Enabled || !p.AutodiscoveryEnabled {
				continue
			}
			if len(p.EncryptedKey) > 0 {
				auth.WarmKeyCache(p.EncryptedKey, p.KeyNonce, p.KeySalt, deps.cfg.MasterKey)
			}
			enabledProviders = append(enabledProviders, p)
		}
		provider.WarmProviderCacheAt(enabledProviders, providerMark)
	}
	// Every provider key, enabled or not, joins the credential mask's held set;
	// a disabled provider is the one a relay is most likely to quote. Synchronous
	// like the warm above: the set has to be complete before the listener opens,
	// and the rows that warm just derived are cache hits here, so the extra cost
	// is the disabled and non-autodiscovery rows at a few milliseconds each.
	held, failed := provider.HoldKeys(ctx, deps.providerRepo, deps.cfg.MasterKey)
	debuglog.Info("cache: provider keys held for the credential mask", "held", held, "failed", failed)

	modelGen := model.CacheGen()
	enabledModels, err := deps.modelRepo.ListEnabled(ctx)
	if err != nil {
		debuglog.Error("cache: warm failed to list models", "error", err)
	} else {
		model.WarmModelCacheAt(enabledModels, modelGen)
	}

	failoverGen := failover.CacheGen()
	failoverGroups, err := deps.failoverRepo.List(ctx)
	if err != nil {
		debuglog.Error("cache: warm failed to list failover groups", "error", err)
	} else {
		failover.WarmFailoverCacheAt(failoverGroups, failoverGen)
	}

	settingsRepo.WarmCache(ctx)

	debuglog.Info("cache: key, provider, model, failover, and settings caches warmed")
}

// initKeyCacheTTL seeds the key cache TTL from settings and reacts to changes.
func initKeyCacheTTL(settingsRepo *settings.Repository) {
	auth.SetKeyCacheTTL(settingsRepo.GetDuration(context.Background(), "key_cache_ttl", auth.DefaultKeyCacheTTL))
	settingsRepo.RegisterOnChange(func(key, _ string) {
		if key != "key_cache_ttl" {
			return
		}
		// Re-read through the same getter the startup seed uses rather than
		// parsing the notified value: a reset-to-default arrives as "", and
		// GetDuration already yields the default for an absent or unparseable
		// value and accepts the day suffix the seed accepts. A read the store
		// could not serve keeps the current value: the default is what an
		// absent row means, not what a failed read means.
		d, err := settingsRepo.GetDurationChecked(context.Background(), "key_cache_ttl", auth.DefaultKeyCacheTTL)
		if err != nil {
			debuglog.Warn("keycache: key_cache_ttl could not be re-read, keeping current value", "error", err)
			return
		}
		if d <= 0 {
			debuglog.Warn("keycache: key_cache_ttl is not positive, keeping current value", "value", d)
			return
		}
		auth.SetKeyCacheTTL(d)
		debuglog.Info("keycache: TTL updated", "ttl", d)
	})
}

// openDatabase connects to the database, refuses an empty one that a used
// instance reached (checkEmptyDatabase), and applies the migrations. The
// admin-token file is read first, before admin.New can create it, and the
// refusal comes before Migrate, so a refused start writes nothing to the
// database. On failure the pool is closed and the returned message names the
// step for the fatal log line.
func openDatabase(ctx context.Context, cfg *config.Config) (*db.DB, string, error) {
	usedBefore, err := admin.TokenFileExists(cfg.DataDir)
	if err != nil {
		return nil, "startup: failed to check the admin token file", err
	}
	database, err := db.Open(ctx, cfg.DatabaseURL, cfg.DBMaxConns, cfg.DBMinConns)
	if err != nil {
		return nil, "startup: failed to connect to database", err
	}
	msg, err := guardAndMigrate(ctx, database, cfg, usedBefore)
	if err != nil {
		database.Close()
		return nil, msg, err
	}
	return database, "", nil
}

// guardAndMigrate is openDatabase's work after the connection, split out so
// every failure past Open closes the pool in one place.
func guardAndMigrate(ctx context.Context, database *db.DB, cfg *config.Config, usedBefore bool) (string, error) {
	empty, err := database.IsEmpty(ctx)
	if err != nil {
		return "startup: failed to inspect the database", err
	}
	if err := checkEmptyDatabase(cfg.DataDir, usedBefore, empty, cfg.AllowEmptyDatabase); err != nil {
		return "startup: empty database refused", err
	}
	if err := database.Migrate(ctx); err != nil {
		// A REFUSED run decided not to touch this database (a migration that
		// will not upgrade this install, or a ledger that is another
		// application's) and its own message says what the operator has to
		// change; one that FAILED hit something that went wrong on its own (a
		// timeout, an unreadable file, a statement the database rejected).
		if errors.Is(err, db.ErrMigrations) {
			return "startup: database migration refused", err
		}
		return "startup: database migration failed", err
	}
	return "", nil
}

// checkEmptyDatabase decides whether startup may set up an empty database.
// usedBefore is true when dataDir holds an admin-token file, which is
// written only after the first successful migration; empty is true when the
// database has never been migrated. Both together mean the database this
// instance used before is not the one it reached, and migrating would quietly
// start over in the wrong place, so the start is refused unless allow (the
// ALLOW_EMPTY_DATABASE override) is set. The one warning is logged only when
// the override turns a refusal into a pass.
func checkEmptyDatabase(dataDir string, usedBefore, empty, allow bool) error {
	if !usedBefore || !empty {
		return nil
	}
	if allow {
		debuglog.Warn("startup: ALLOW_EMPTY_DATABASE is set, so an empty database is being set up although DATA_DIR shows this instance was used before; remove the variable after this start and recreate the container (docker compose up -d), because a plain restart keeps the old value", "data_dir", dataDir)
		return nil
	}
	return fmt.Errorf("refusing to start: the database is empty, but DATA_DIR (%s) holds an admin-token file, so this instance was used before. "+
		"Likely causes: the PostgreSQL data directory was moved, renamed or not mounted, so a new empty one was created; "+
		"the volume path or DATABASE_URL points at the wrong database; "+
		"a PostgreSQL upgrade was left half done; "+
		"or this instance never finished its first start. "+
		"Nothing has been written to the database. Point the app at the right database, or finish the upgrade "+
		"(https://github.com/hugalafutro/model-hotel/wiki/Upgrading-PostgreSQL), and start again. "+
		"If an empty database is what you want, set ALLOW_EMPTY_DATABASE=true for one start, then remove it and recreate the container "+
		"(docker compose up -d), because a plain restart keeps the old value", dataDir)
}
