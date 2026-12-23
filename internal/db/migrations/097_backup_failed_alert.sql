-- Append the new default-on alert event backup.failed to an operator's saved
-- alert selection.
--
-- Same reasoning and same shape as 096_quota_status_alerts.sql: marking a
-- catalog entry DefaultOn only reaches installs that never saved a picker
-- selection, and a failed scheduled backup is exactly the silent failure an
-- operator with a customized selection still wants to hear about. The
-- statement is idempotent; it appends one whole entry only when the stored CSV
-- holds at least one real entry and does not already carry the type
-- (whole-entry match on a whitespace-stripped copy, strpos not LIKE because '_'
-- is a LIKE wildcard). An absent key gets no row, an empty or separators-only
-- value stays as the operator's "nothing" choice, and a value already ending
-- in a comma gains no blank entry.
--
-- Keep this in step with the DefaultOn entries in internal/alert/catalog.go;
-- TestBackupFailedMigrationMatchesTheCatalog guards the pairing.
UPDATE settings
SET value = value
         || CASE WHEN value ~ ',\s*$' THEN '' ELSE ',' END
         || 'backup.failed',
    updated_at = now()
WHERE key = 'alert_events'
  AND btrim(regexp_replace(value, '\s', '', 'g'), ',') <> ''
  AND strpos(',' || regexp_replace(value, '\s', '', 'g') || ',', ',backup.failed,') = 0;
