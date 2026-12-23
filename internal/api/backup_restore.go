package api

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/hugalafutro/model-hotel/internal/clientip"
	"github.com/hugalafutro/model-hotel/internal/db"
	"github.com/hugalafutro/model-hotel/internal/debuglog"
	"github.com/hugalafutro/model-hotel/internal/events"
	"github.com/hugalafutro/model-hotel/internal/user"
)

// restoreResult is returned after a successful restore.
type restoreResult struct {
	MigrationCount int `json:"migration_count"`
	KnownCount     int `json:"known_count"`
}

// tocEntry represents a parsed entry from pg_restore --list output.
type tocEntry struct {
	EntryNumber int
	ObjectType  string
	Schema      string
	Name        string
}

// dangerousObjectTypes are PostgreSQL object types that should not appear
// in a legitimate model-hotel backup. Their presence suggests a tampered
// or non-application dump.
var dangerousObjectTypes = map[string]bool{
	"FUNCTION":          true,
	"AGGREGATE":         true,
	"TRIGGER":           true,
	"EXTENSION":         true,
	"PROCEDURE":         true,
	"OPERATOR":          true,
	"CAST":              true,
	"COLLATION":         true,
	"CONVERSION":        true,
	"DOMAIN":            true,
	"EVENT TRIGGER":     true,
	"FOREIGN DATA":      true,
	"FOREIGN TABLE":     true,
	"MATERIALIZED VIEW": true,
	"RULE":              true,
	"SERVER":            true,
	"TYPE":              true,
}

// twoWordPrefixes maps first words that combine with a second word to form
// a two-word object type (e.g. TABLE+DATA=TABLE DATA, FK+CONSTRAINT=FK CONSTRAINT).
var twoWordPrefixes = map[string]map[string]bool{
	"TABLE":        {"DATA": true},
	"FK":           {"CONSTRAINT": true},
	"SEQUENCE":     {"SET": true, "OWNED": true},
	"DEFAULT":      {"ACL": true, "PRIVILEGES": true},
	"EVENT":        {"TRIGGER": true},
	"FOREIGN":      {"TABLE": true, "DATA": true, "SERVER": true},
	"MATERIALIZED": {"VIEW": true},
}

// parseTOC parses the output of pg_restore --list into structured entries.
// Only extracts entry number, object type, schema, and name. The name
// extraction varies by type: for TABLE/TABLE DATA it's the table name,
// for CONSTRAINT/FK CONSTRAINT it's the constraint name (last before owner).
// For other types with 4+ after-type fields (e.g. INDEX), the Name field
// may be incorrect; only TABLE, TABLE DATA, and CONSTRAINT names are
// considered reliable for lookups.
func parseTOC(listOutput string) []tocEntry {
	var entries []tocEntry
	scanner := bufio.NewScanner(strings.NewReader(listOutput))
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" || strings.HasPrefix(line, ";") {
			continue
		}
		parts := strings.SplitN(line, ";", 2)
		if len(parts) != 2 {
			continue
		}
		var entryNum int
		if _, err := fmt.Sscanf(strings.TrimSpace(parts[0]), "%d", &entryNum); err != nil {
			continue
		}
		right := strings.TrimSpace(parts[1])
		fields := strings.Fields(right)
		if len(fields) < 3 {
			continue
		}
		objType := fields[2]
		typeWordCount := 1
		if qualifiers, ok := twoWordPrefixes[fields[2]]; ok && len(fields) > 3 && qualifiers[fields[3]] {
			objType = fields[2] + " " + fields[3]
			typeWordCount = 2
		}

		// After type: schema [table_name] object_name [owner]
		// For TABLE/TABLE DATA: schema name owner
		// For CONSTRAINT/FK CONSTRAINT: schema table_name constraint_name owner
		// For INDEX: schema index_name owner (or schema table_name index_name for some)
		// Name extraction varies by type and field count:
		// TABLE/TABLE DATA/SEQUENCE: schema name [owner] -> name is afterType[1]
		// CONSTRAINT/FK CONSTRAINT: schema table_name constraint_name [owner]
		//   -> with owner (4+): name is afterType[len-2]
		//   -> without owner (3): name is afterType[2]
		schema := ""
		name := ""
		afterType := fields[2+typeWordCount:]
		switch {
		case len(afterType) >= 4:
			// schema table_name object_name owner (constraint types with owner)
			schema = afterType[0]
			if objType == "FK CONSTRAINT" || objType == "CONSTRAINT" {
				name = afterType[len(afterType)-2]
			} else {
				name = afterType[1]
			}
		case len(afterType) == 3:
			// schema table_name object_name (constraint types without owner)
			schema = afterType[0]
			if objType == "FK CONSTRAINT" || objType == "CONSTRAINT" {
				name = afterType[2]
			} else {
				name = afterType[1]
			}
		case len(afterType) == 2:
			// schema name (no owner or name is last)
			schema = afterType[0]
			name = afterType[1]
		case len(afterType) == 1:
			name = afterType[0]
		}

		entries = append(entries, tocEntry{
			EntryNumber: entryNum,
			ObjectType:  objType,
			Schema:      schema,
			Name:        name,
		})
	}
	return entries
}

// checkDangerousObjects scans TOC entries for object types that should
// not appear in a legitimate application backup.
func checkDangerousObjects(entries []tocEntry) []string {
	var found []string
	for _, e := range entries {
		if dangerousObjectTypes[e.ObjectType] {
			found = append(found, fmt.Sprintf("%s %s.%s", e.ObjectType, e.Schema, e.Name))
		}
	}
	return found
}

// findSchemaMigrationsEntry returns the TOC entry number for the
// schema_migrations TABLE DATA entry, or 0 if not found.
func findSchemaMigrationsEntry(entries []tocEntry) int {
	for _, e := range entries {
		if e.ObjectType == "TABLE DATA" && e.Name == "schema_migrations" {
			return e.EntryNumber
		}
	}
	return 0
}

// extractMigrationNames runs pg_restore with a filtered list to extract
// only the schema_migrations table data, then parses the COPY block
// to find the migration names stored in the dump.
func extractMigrationNames(pgRestorePath, dumpPath string, schemaMigrationsEntry int) ([]string, error) {
	filterContent := fmt.Sprintf("%d;\n", schemaMigrationsEntry)
	filterFile, err := os.CreateTemp("", "restore-filter-*.txt")
	if err != nil {
		return nil, fmt.Errorf("failed to create filter file: %w", err)
	}
	//nolint:errcheck // cleanup: filter file removed after pg_restore
	defer os.Remove(filterFile.Name())

	if _, err := filterFile.WriteString(filterContent); err != nil {
		filterFile.Close() //nolint:errcheck,gosec // error path: closing after write failure
		return nil, fmt.Errorf("failed to write filter file: %w", err)
	}
	if err := filterFile.Close(); err != nil {
		return nil, fmt.Errorf("failed to close filter file: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	//nolint:gosec // pgRestorePath is a configured binary path
	cmd := exec.CommandContext(ctx, pgRestorePath,
		"-L", filterFile.Name(),
		"-f", "-",
		dumpPath,
	)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("pg_restore filter failed: %w (stderr: %s)", err, strings.TrimSpace(stderr.String()))
	}

	return parseMigrationNamesFromSQL(stdout.String()), nil
}

// parseMigrationNamesFromSQL extracts migration names from the SQL output
// of a filtered pg_restore. Looks for the COPY public.schema_migrations
// block and extracts the name column (second field, tab-separated).
func parseMigrationNamesFromSQL(sqlOutput string) []string {
	var names []string
	inCopy := false
	scanner := bufio.NewScanner(strings.NewReader(sqlOutput))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "COPY public.schema_migrations") {
			inCopy = true
			continue
		}
		if inCopy {
			if line == "\\." {
				break
			}
			fields := strings.Split(line, "\t")
			if len(fields) >= 2 {
				names = append(names, fields[1])
			}
		}
	}
	return names
}

// compareMigrations checks the dump's migration names against the app's
// known migrations. Returns unknown migrations (present in dump but not
// in the app), indicating the dump is from a newer version.
func compareMigrations(dumpMigrations []string) []string {
	knownSet := make(map[string]struct{})
	for _, m := range db.KnownMigrations() {
		knownSet[m] = struct{}{}
	}

	var unknown []string
	for _, m := range dumpMigrations {
		if _, ok := knownSet[m]; !ok {
			unknown = append(unknown, m)
		}
	}
	return unknown
}

// RestoreBackup validates and restores a database backup from an uploaded .dump file.
// The request must include the admin token in the multipart form for explicit confirmation.
// Pre-restore validation:
//  0. The archive header must be a custom-format dump the client chosen for
//     this server can read (see restoreClient)
//  1. pg_restore --list validates the dump format and checks for dangerous objects
//  2. Extracts schema_migrations from the dump and compares against known migrations
//  3. Rejects dumps from newer versions (unknown migrations)
//
// After successful restore, the process exits so Docker can restart it with fresh caches.
func (h *BackupHandler) RestoreBackup(w http.ResponseWriter, r *http.Request) {
	if !h.backupMu.TryLock() {
		respondError(w, "backup or restore already in progress", nil, http.StatusConflict)
		return
	}
	defer h.backupMu.Unlock()

	upload, ok := h.saveUploadedDump(w, r)
	if !ok {
		return
	}
	tmpPath := upload.tmpPath
	//nolint:errcheck // cleanup: temp file removed after processing
	defer os.Remove(tmpPath)

	if !h.verifyUploadedDump(w, clientip.From(r), upload) {
		return
	}

	client, ok := h.restoreClient(r.Context(), w, tmpPath)
	if !ok {
		return
	}

	dumpMigrations, ok := validateRestoreDump(w, client.pgRestore, tmpPath)
	if !ok {
		return
	}

	if !h.runPgRestore(w, client.pgRestore, tmpPath) {
		return
	}

	debuglog.Info("backup: restored", "migrations_in_dump", len(dumpMigrations))
	events.Publish(events.Event{
		Type:     "backup.restored",
		Severity: "success",
		Source:   "backup",
		Message:  "Database restored successfully. Restarting...",
		Metadata: map[string]any{"migration_count": len(dumpMigrations)},
	})

	// Respond before exiting so the client gets the success response
	result := restoreResult{
		MigrationCount: len(dumpMigrations),
		KnownCount:     len(db.KnownMigrations()),
	}
	writeJSON(w, result)

	// Exit the process so Docker restarts it with fresh caches and
	// re-runs any missing migrations against the restored database.
	go func() {
		time.Sleep(500 * time.Millisecond) // give the HTTP response time to flush
		os.Remove(tmpPath)                 //nolint:errcheck,gosec // best-effort cleanup before exit
		h.exit(0)
	}()
}

// uploadedDump is a restore upload that has been authenticated and saved: the
// temp file to work from, the filename the upload declared (which the signature
// binds), and the signature the caller supplied, if any.
type uploadedDump struct {
	tmpPath   string
	name      string
	signature string
}

// stepUpAuthorized reports whether the restore form's admin_token field
// authorizes the restore; see saveUploadedDump. Only the admin token counts,
// never a session token: the dashboard cookie carries the raw session token,
// so a session accepted here would let a stolen session be its own step-up.
//
// With TOTP enabled (read live, here) the request itself must also be an admin
// session. The auth middleware checked TOTP when it ran, so a raw-token request
// admitted while TOTP was off is refused if TOTP was enabled since.
func (h *BackupHandler) stepUpAuthorized(r *http.Request, formToken string) bool {
	if !h.adminMgr.Validate(formToken) {
		return false
	}
	totpOn := h.totpEnabled != nil && h.totpEnabled()
	if !totpOn {
		return true
	}
	id := user.IdentityFrom(r.Context())
	return id.IsAdmin() && id.ViaSession
}

// saveUploadedDump validates the multipart upload (size limit, admin token,
// dump file) and streams it to a temp file in the backup dir, returning it for
// the caller to verify and clean up. It writes the appropriate HTTP error and
// returns ok=false on any failure (removing the temp file if it was created).
//
// Every form field is read here, where the MaxBytesReader bound above is in
// scope, rather than from the request later on.
func (h *BackupHandler) saveUploadedDump(w http.ResponseWriter, r *http.Request) (upload uploadedDump, ok bool) {
	// Limit upload size (100MB)
	r.Body = http.MaxBytesReader(w, r.Body, 100*1024*1024)

	// Parse multipart form (32MB max in-memory)
	if err := r.ParseMultipartForm(32 << 20); err != nil { //nolint:gosec // bounded by MaxBytesReader above
		respondBadRequest(w, "failed to parse multipart form", err)
		return uploadedDump{}, false
	}

	// The form field is the restore's step-up: the admin token, re-typed.
	// When TOTP 2FA is enabled the raw admin token is a first factor only, so
	// it is accepted here only on a request the auth middleware admitted on an
	// admin session (a password and TOTP, passkey or SSO login), never on a
	// raw-token bearer. The admin token is the only credential the field
	// accepts, for the dashboard and header-bearer clients alike; a session
	// token never counts.
	adminToken := r.FormValue("admin_token")
	if adminToken == "" {
		debuglog.Warn("auth: backup restore with missing admin token", "remote_addr", clientip.From(r))
		respondError(w, "invalid admin token", nil, http.StatusUnauthorized)
		return uploadedDump{}, false
	}
	if !h.stepUpAuthorized(r, adminToken) {
		// respondError stays silent for a 401 with no err, so log the failed
		// restore attempt here (remote address only, never the token).
		debuglog.Warn("auth: backup restore with invalid admin token", "remote_addr", clientip.From(r))
		respondError(w, "invalid admin token", nil, http.StatusUnauthorized)
		return uploadedDump{}, false
	}

	// Get uploaded file. The header carries the name the signature binds.
	file, header, err := r.FormFile("dump")
	if err != nil {
		respondBadRequest(w, "missing dump file", err)
		return uploadedDump{}, false
	}
	//nolint:errcheck // cleanup: multipart file handle
	defer file.Close()

	// Ensure backup directory exists
	if err := os.MkdirAll(h.backupDir, 0o750); err != nil {
		respondError(w, "failed to create backup directory", err, http.StatusInternalServerError)
		return uploadedDump{}, false
	}

	// Save to temp file
	tmpFile, err := os.CreateTemp(h.backupDir, "restore-*.dump")
	if err != nil {
		respondError(w, "failed to create temp file", err, http.StatusInternalServerError)
		return uploadedDump{}, false
	}
	tmpPath := tmpFile.Name()

	_, err = io.Copy(tmpFile, file)
	// Close is part of the write: a delayed write failure surfaces here, and
	// an incomplete dump must never reach validation.
	if cerr := tmpFile.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmpPath) // error path: discard partial temp file
		respondError(w, "failed to save uploaded file", err, http.StatusInternalServerError)
		return uploadedDump{}, false
	}

	name := ""
	if header != nil {
		name = filepath.Base(header.Filename)
	}
	return uploadedDump{tmpPath: tmpPath, name: name, signature: r.FormValue("signature")}, true
}

// verifyUploadedDump checks an uploaded dump against a signature supplied with
// it, before any of its contents are parsed. A restore consumes an upload, not
// a file from the backup directory, so the signature has to travel with it: the
// operator pastes the contents of the dump's .sig sidecar into the "signature"
// form field. A mismatch is fatal. An absent signature does not block, because
// backups predating signing and dumps from other instances have none and must
// stay restorable, but it is recorded so an unverified restore is never silent.
func (h *BackupHandler) verifyUploadedDump(w http.ResponseWriter, remoteAddr string, upload uploadedDump) bool {
	status, err := verifyUploadedDumpSignature(upload.tmpPath, upload.name, upload.signature, h.masterKey)
	if err != nil {
		respondError(w, "failed to verify dump signature", err, http.StatusInternalServerError)
		return false
	}
	if status == backupSigInvalid {
		debuglog.Error("backup: restore rejected, signature mismatch", "remote_addr", remoteAddr)
		events.Publish(events.Event{
			Type:     "backup.integrity_failed",
			Severity: "error",
			Source:   "backup",
			Message:  "Restore rejected: the uploaded dump does not match the signature supplied with it",
		})
		respondBadRequest(w, "dump does not match the signature supplied with it (the signature also covers the backup's filename, so a renamed download will not verify)", nil)
		return false
	}
	if status != backupSigValid {
		debuglog.Warn("backup: restoring a dump whose integrity was not verified")
		events.Publish(events.Event{
			Type:     "backup.restore_unverified",
			Severity: "warning",
			Source:   "backup",
			Message:  "Restoring a dump with no signature to check it against; its contents are trusted on the operator's say-so",
		})
	}
	return true
}

// validateRestoreDump inspects a saved dump with pg_restore --list and rejects
// it unless it is a safe, same-or-older model-hotel backup: no dangerous
// objects, contains schema_migrations, and no migrations newer than this build.
// It writes the appropriate HTTP error and returns ok=false on rejection;
// otherwise it returns the dump's migration names. pgRestorePath is the
// pg_restore restoreClient chose, which runPgRestore then runs too.
func validateRestoreDump(w http.ResponseWriter, pgRestorePath, tmpPath string) (dumpMigrations []string, ok bool) {
	// Step 1: Validate dump format with pg_restore --list
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	//nolint:gosec // pgRestorePath is a configured binary path
	listCmd := exec.CommandContext(ctx, pgRestorePath, "--list", tmpPath)
	var listStdout, listStderr bytes.Buffer
	listCmd.Stdout = &listStdout
	listCmd.Stderr = &listStderr

	if err := listCmd.Run(); err != nil {
		respondBadRequest(w, "invalid dump file: pg_restore --list failed", err)
		return nil, false
	}

	// Step 2: Check for dangerous objects
	entries := parseTOC(listStdout.String())
	dangerous := checkDangerousObjects(entries)
	if len(dangerous) > 0 {
		debuglog.Warn("backup: restore rejected - dangerous objects in dump", "objects", strings.Join(dangerous, ", "))
		respondBadRequest(w, fmt.Sprintf("dump contains dangerous objects: %s", strings.Join(dangerous, ", ")), nil)
		return nil, false
	}

	// Step 3: Extract and compare migrations
	schemaEntry := findSchemaMigrationsEntry(entries)
	if schemaEntry == 0 {
		debuglog.Warn("backup: restore rejected - no schema_migrations in dump")
		respondBadRequest(w, "dump does not contain schema_migrations table - not a model-hotel backup", nil)
		return nil, false
	}

	dumpMigrations, err := extractMigrationNames(pgRestorePath, tmpPath, schemaEntry)
	if err != nil {
		respondError(w, "failed to extract migration info from dump", err, http.StatusInternalServerError)
		return nil, false
	}

	unknownMigrations := compareMigrations(dumpMigrations)
	if len(unknownMigrations) > 0 {
		debuglog.Warn("backup: restore rejected - newer version dump", "unknown_migrations", strings.Join(unknownMigrations, ", "))
		respondBadRequest(w, fmt.Sprintf(
			"dump is from a newer version (unknown migrations: %s). Downgrade restore is not supported.",
			strings.Join(unknownMigrations, ", "),
		), nil)
		return nil, false
	}

	return dumpMigrations, true
}

// runPgRestore runs pg_restore --clean --if-exists against the configured
// database, stripping the password from the connection URL onto PGPASSWORD. The
// pg_restore path is resolved once by restoreClient and threaded in. It
// writes an HTTP error and returns false if the restore command fails.
func (h *BackupHandler) runPgRestore(w http.ResponseWriter, pgRestorePath, tmpPath string) bool {
	restoreCtx, restoreCancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer restoreCancel()

	restoreConnURL, restoreEnv := pgCommandEnv(h.databaseURL)

	//nolint:gosec // pgRestorePath is a configured binary path
	restoreCmd := exec.CommandContext(restoreCtx, pgRestorePath,
		"--clean",
		"--if-exists",
		"--single-transaction",
		"--no-password",
		"-d", restoreConnURL,
		tmpPath,
	)
	restoreCmd.Env = restoreEnv

	var restoreStderr bytes.Buffer
	restoreCmd.Stderr = &restoreStderr

	if err := restoreCmd.Run(); err != nil {
		debuglog.Error("backup: pg_restore failed", "output", strings.TrimSpace(restoreStderr.String()), "error", err)
		respondError(w, "pg_restore failed - check server logs for details", err, http.StatusInternalServerError)
		return false
	}

	return true
}
