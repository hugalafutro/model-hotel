package api

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hugalafutro/model-hotel/internal/debuglog"
	"github.com/hugalafutro/model-hotel/internal/settings"
)

// ── Scheduler ────────────────────────────────────────────────────────

// backupSchedulerIdlePoll is how often the scheduler re-checks the
// backup_enabled setting while disabled, so that toggling backups on at
// runtime takes effect promptly instead of waiting a full backup_interval.
const backupSchedulerIdlePoll = 1 * time.Minute

// backupSchedulerRecheck caps how long one tick sleeps while a backup is not
// yet due. The wait is computed from the interval setting, so a tick that
// slept the whole remainder of a 24h interval kept an interval the operator
// shortened to an hour waiting out the old day. Waking this often re-reads the
// setting; the dump itself still runs on the interval.
const backupSchedulerRecheck = 5 * time.Minute

// backupIntervalFloor is the shortest backup_interval the scheduler runs on, so
// a tiny value cannot dump back to back. The ceiling is settings.MaxBackupInterval,
// so a value written past it through the API or a config sync cannot park the
// scheduler indefinitely.
const backupIntervalFloor = 5 * time.Minute

// StartScheduler starts the periodic backup scheduler goroutine and returns a
// channel closed once that goroutine has returned, so a caller that owns the
// process lifetime can join it during shutdown instead of closing the pool
// under a backup still running. A call that finds a scheduler already running
// gets that scheduler's channel, so joining on it waits for the goroutine that
// actually exists; only a call with no settings store, which starts nothing and
// leaves nothing running, hands back an already-closed channel.
//
// The goroutine always runs (regardless of the current backup_enabled
// value) and re-reads backup_enabled and backup_interval from the settings
// store on every tick. This lets the toggle take effect at runtime without
// a server restart: when disabled it polls on a short idle interval; when
// enabled it creates a backup and applies the rotation scheme, then sleeps
// for backup_interval.
func (h *BackupHandler) StartScheduler(ctx context.Context) <-chan struct{} {
	stopped := make(chan struct{})
	if h.settingsRepo == nil {
		close(stopped)
		return stopped
	}
	// Guard against double-launch leaking the previous goroutine.
	h.schedulerCancelMu.Lock()
	if h.schedulerCancel != nil {
		running := h.schedulerStopped
		h.schedulerCancelMu.Unlock()
		return running
	}

	schedCtx, cancel := context.WithCancel(ctx)
	h.schedulerCancel = cancel
	h.schedulerStopped = stopped
	h.schedulerCancelMu.Unlock()
	debuglog.Info("backup: scheduler started")

	go func() {
		// Registered first so it runs last: a joiner is released only once the
		// panic handler below has had its say.
		defer close(stopped)
		defer func() {
			if r := recover(); r != nil {
				debuglog.Error("backup: scheduler panic recovered", "panic", r)
				// Reset so StartScheduler can restart the scheduler.
				h.schedulerCancelMu.Lock()
				h.schedulerCancel = nil
				h.schedulerCancelMu.Unlock()
			}
		}()
		h.removeStalePartials()
		h.logPgClientChoice(schedCtx)
		// Initial delay to let the server fully start
		select {
		case <-schedCtx.Done():
			return
		case <-h.after(1 * time.Minute):
		}

		for {
			sleep := h.schedulerTick(schedCtx)

			select {
			case <-schedCtx.Done():
				debuglog.Info("backup: scheduler stopped")
				return
			case <-h.after(sleep):
			}
		}
	}()
	return stopped
}

// StopScheduler stops the periodic backup scheduler.
func (h *BackupHandler) StopScheduler() {
	h.schedulerCancelMu.Lock()
	defer h.schedulerCancelMu.Unlock()
	if h.schedulerCancel != nil {
		h.schedulerCancel()
		h.schedulerCancel = nil
	}
}

// schedulerTick runs one scheduler cycle and returns how long to sleep before
// the next. Settings are re-read on every tick so a change takes effect
// without a restart. The interval runs from the last scheduled backup on
// disk, not from process start: a restart inside the interval sleeps out the
// remainder instead of paying a fresh pg_dump every deploy.
func (h *BackupHandler) schedulerTick(ctx context.Context) time.Duration {
	if !h.settingsRepo.GetBool(ctx, "backup_enabled", false) {
		return backupSchedulerIdlePoll
	}
	interval := min(max(h.settingsRepo.GetDuration(ctx, "backup_interval", settings.DefaultBackupInterval), backupIntervalFloor), settings.MaxBackupInterval)
	if wait := h.scheduledBackupWait(interval, time.Now()); wait > 0 {
		debuglog.Debug("backup: last scheduled backup is recent, waiting", "wait", wait.Round(time.Second).String())
		return min(wait, backupSchedulerRecheck)
	}
	h.runScheduledBackup(ctx)
	return min(interval, backupSchedulerRecheck)
}

// scheduledBackupWait returns how long the scheduler still has to wait before
// the next scheduled backup is due, judged by the newest scheduler-written
// dump in the backup directory, or zero when one is due now. Manual and Front
// Desk backups do not count: they are the operator's, and a scheduled backup
// is due on its own clock regardless. The scheduler's last attempt anchors the
// interval too, so a dump that keeps failing is retried (and alerted) once per
// interval. With no attempt yet, an unreadable directory reads as due.
func (h *BackupHandler) scheduledBackupWait(interval time.Duration, now time.Time) time.Duration {
	newest := h.lastScheduledAttempt
	// An unreadable directory leaves only the attempt as the anchor.
	if backups, err := h.listBackupFiles(); err == nil {
		// Newest first, so the first scheduled entry is the file anchor.
		for _, b := range backups {
			if b.Origin != "scheduled" {
				continue
			}
			// A dump stamped in the future (a clock step, a copied volume) is
			// no anchor at all: trusting it would park the scheduler for as
			// long as the stamp is ahead, so only the attempt counts.
			if b.modTime.After(now) {
				debuglog.Warn("backup: newest scheduled backup is stamped in the future, ignoring it as the interval anchor", "stamp", b.modTime.Format(time.RFC3339))
			} else if b.modTime.After(newest) {
				newest = b.modTime
			}
			break
		}
	}
	if newest.IsZero() || newest.After(now) {
		return 0
	}
	return max(newest.Add(interval).Sub(now), 0)
}

// removeStalePartials deletes dumps a previous process was killed in the
// middle of writing, and restore uploads (restore-*.dump, the temp file a
// restore reads from) a previous process was killed before removing. Both are
// invisible to the listing, so nothing else would ever reclaim them. It runs
// under the backup lock, which a restore holds from upload to finish, so a
// scheduler restarted beside a manual backup or restore in progress cannot
// sweep that operation's file; when the lock is busy the sweep simply waits
// for the next start.
func (h *BackupHandler) removeStalePartials() {
	if !h.backupMu.TryLock() {
		return
	}
	defer h.backupMu.Unlock()
	entries, err := os.ReadDir(h.backupDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || (!strings.HasSuffix(e.Name(), backupPartialSuffix) && !isRestoreUpload(e.Name())) {
			continue
		}
		if err := os.Remove(filepath.Join(h.backupDir, e.Name())); err == nil {
			debuglog.Info("backup: removed a partial dump from an interrupted run", "filename", e.Name())
		}
	}
}

// isRestoreUpload matches the temp file saveUploadedDump creates
// (os.CreateTemp "restore-*.dump"); a finished backup is backup_*.dump.
func isRestoreUpload(name string) bool {
	return strings.HasPrefix(name, "restore-") && strings.HasSuffix(name, ".dump")
}

// runScheduledBackup creates a backup and applies the rotation scheme.
// It uses the same pg_dump logic as CreateBackup but without HTTP request/response.
func (h *BackupHandler) runScheduledBackup(ctx context.Context) {
	if !h.backupMu.TryLock() {
		// Not an attempt: the anchor stays where it was, so the still-due
		// dump runs on the next re-check once the manual operation is done.
		debuglog.Warn("backup: scheduler skip, operation in progress")
		return
	}
	defer h.backupMu.Unlock()
	// Anchors the interval whether or not the dump lands (see the field).
	h.lastScheduledAttempt = time.Now()

	if _, err := h.createDump(ctx, "auto", scheduledDumpCompression, "Scheduled backup created", ""); err != nil {
		debuglog.Error("backup: scheduled backup failed", "error", err)
		return
	}

	// Apply rotation
	backups, err := h.listBackupFiles()
	if err != nil {
		debuglog.Error("backup: failed to list backups for rotation", "error", err)
		return
	}
	son, father, grandfather := h.getRetentionSettings(ctx)
	classification := classifyBackups(scheduledBackups(backups), son, father, grandfather, time.Now())
	h.pruneBackups(classification.Prune)
}
