package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hugalafutro/model-hotel/internal/debuglog"
)

// Backups and restores run pg_dump and pg_restore from the PostgreSQL client
// whose major fits the server's: pg_dump and pg_restore refuse a server newer
// than themselves, and pg_restore 17 and later emit settings (SET
// transaction_timeout) that a 16 server rejects. The image ships more than
// one client, so the tools are chosen per operation from the server's major,
// and PATH is only one more candidate, never a fallback.

// pgDirLayout is one versioned client directory layout: the directory for
// major N is prefix + N + suffix.
type pgDirLayout struct{ prefix, suffix string }

// pgClientLayouts are the versioned layouts searched: Alpine (the app image
// ships client 16 in /usr/libexec/postgresql16/ and 18 in
// /usr/libexec/postgresql18/) and Debian/Ubuntu.
var pgClientLayouts = []pgDirLayout{
	{prefix: "/usr/libexec/postgresql", suffix: ""},
	{prefix: "/usr/lib/postgresql/", suffix: "/bin"},
}

// pgClient is one resolved client: the pg_dump and pg_restore an operation
// runs, their major, and the server major it was chosen for.
type pgClient struct {
	major       int
	serverMajor int
	pgDump      string
	pgRestore   string
}

// pgClientError is the fail-closed outcome of client selection: no installed
// client fits the server, or the server's version could not be read
// (ServerMajor 0). Error is a client-safe English sentence.
type pgClientError struct {
	ServerMajor  int
	ClientMajors []int
}

func (e *pgClientError) Error() string {
	installed := "no PostgreSQL client is installed"
	if len(e.ClientMajors) > 0 {
		parts := make([]string, len(e.ClientMajors))
		for i, m := range e.ClientMajors {
			parts[i] = strconv.Itoa(m)
		}
		installed = "installed clients: " + strings.Join(parts, ", ")
	}
	if e.ServerMajor <= 0 {
		return "cannot read the PostgreSQL server version, so no backup client can be chosen (" + installed + ")"
	}
	return fmt.Sprintf("no installed PostgreSQL client can back up or restore a PostgreSQL %d server (%s)", e.ServerMajor, installed)
}

// pgClientPairedMajor is the only client major a server at or below it may
// use: an older client cannot dump a 16 server, and a newer pg_restore emits
// settings a 16 server rejects.
const pgClientPairedMajor = 16

// choosePgClientMajor applies the selection rule to the server major and the
// installed client majors (sorted ascending): a server at or below 16 takes
// client 16 exactly, a newer server the lowest client at or above its own
// major. An unknown server (major <= 0) or no fitting client is an error.
func choosePgClientMajor(serverMajor int, candidates []int) (int, *pgClientError) {
	fail := &pgClientError{ServerMajor: max(serverMajor, 0), ClientMajors: slices.Clone(candidates)}
	if fail.ClientMajors == nil {
		fail.ClientMajors = []int{}
	}
	if serverMajor <= 0 {
		return 0, fail
	}
	if serverMajor <= pgClientPairedMajor {
		if slices.Contains(candidates, pgClientPairedMajor) {
			return pgClientPairedMajor, nil
		}
		return 0, fail
	}
	for _, m := range candidates {
		if m >= serverMajor {
			return m, nil
		}
	}
	return 0, fail
}

// discoverPgClients finds every installed client that has both tools: each
// versioned directory of the given layouts, plus the pair found on PATH when
// both report the same major. A versioned directory wins over PATH for the
// same major.
func discoverPgClients(layouts []pgDirLayout) map[int]pgClient {
	clients := map[int]pgClient{}
	for _, l := range layouts {
		dirs, _ := filepath.Glob(l.prefix + "*" + l.suffix) // the pattern is fixed, so only ErrBadPattern could come back
		for _, dir := range dirs {
			major, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(dir, l.prefix), l.suffix))
			if err != nil || major <= 0 {
				continue
			}
			if _, seen := clients[major]; seen {
				continue
			}
			dump, restore := filepath.Join(dir, "pg_dump"), filepath.Join(dir, "pg_restore")
			if isExecutable(dump) && isExecutable(restore) {
				clients[major] = pgClient{major: major, pgDump: dump, pgRestore: restore}
			}
		}
	}
	dump, dumpMajor := pathToolMajor("pg_dump")
	restore, restoreMajor := pathToolMajor("pg_restore")
	if dumpMajor > 0 && dumpMajor == restoreMajor {
		if _, seen := clients[dumpMajor]; !seen {
			clients[dumpMajor] = pgClient{major: dumpMajor, pgDump: dump, pgRestore: restore}
		}
	}
	return clients
}

// isExecutable reports whether path is a regular file with an execute bit.
func isExecutable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

// pgToolMajors caches the major each PATH-resolved tool reports, keyed by its
// absolute path, so a probe costs one successful --version run per binary.
var pgToolMajors sync.Map

// pgVersionRe reads the major from `pg_dump --version` output such as
// "pg_dump (PostgreSQL) 16.16".
var pgVersionRe = regexp.MustCompile(`\(PostgreSQL\) (\d+)`)

// pathToolMajor resolves tool on PATH and returns its absolute path and major,
// or major 0 when it is absent or reports no PostgreSQL version. exec.LookPath
// refuses a tool it finds through a relative PATH entry (exec.ErrDot), so a
// path it returns without an error is absolute.
func pathToolMajor(tool string) (string, int) {
	abs, err := exec.LookPath(tool)
	if err != nil {
		return "", 0
	}
	if cached, ok := pgToolMajors.Load(abs); ok {
		return abs, cached.(int)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, abs, "--version").Output() //nolint:gosec // abs is the tool exec.LookPath resolved
	major := parsePgToolMajor(string(out))
	// A failed run is not cached: a transient failure would otherwise exclude
	// the tool until restart.
	if err == nil {
		pgToolMajors.Store(abs, major)
	}
	return abs, major
}

// parsePgToolMajor extracts the major from a tool's --version output, 0 when
// the output names no PostgreSQL version.
func parsePgToolMajor(out string) int {
	m := pgVersionRe.FindStringSubmatch(out)
	if m == nil {
		return 0
	}
	major, _ := strconv.Atoi(m[1]) // the pattern matched digits
	return major
}

// readServerVersionNum opens a short-lived connection with databaseURL and
// returns the server's server_version_num (180007 for 18.7).
func readServerVersionNum(ctx context.Context, databaseURL string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		return 0, err
	}
	defer conn.Close(context.Background()) //nolint:errcheck // read-only session, nothing to flush
	// SHOW answers text, so the number is parsed here.
	var num string
	if err := conn.QueryRow(ctx, "SHOW server_version_num").Scan(&num); err != nil {
		return 0, err
	}
	return strconv.Atoi(num)
}

// pgServerMajor is the major of a server_version_num.
func pgServerMajor(versionNum int) int { return versionNum / 10000 }

// resolvePgClient picks the client one backup or restore runs: it discovers
// the installed clients, reads the server's major over databaseURL, and
// applies choosePgClientMajor. A server version that cannot be read is logged
// here and fails closed like a missing client.
func resolvePgClient(ctx context.Context, databaseURL string) (pgClient, *pgClientError) {
	clients := discoverPgClients(pgClientLayouts)
	majors := make([]int, 0, len(clients))
	for m := range clients {
		majors = append(majors, m)
	}
	slices.Sort(majors)
	serverMajor := 0
	if num, err := readServerVersionNum(ctx, databaseURL); err != nil {
		debuglog.Warn("backup: cannot read the PostgreSQL server version", "error", err)
	} else {
		serverMajor = pgServerMajor(num)
	}
	major, cerr := choosePgClientMajor(serverMajor, majors)
	if cerr != nil {
		return pgClient{}, cerr
	}
	client := clients[major]
	client.serverMajor = serverMajor
	return client, nil
}

// logPgClientChoice reports once which client the backup tooling will use for
// this server, or that none fits.
func (h *BackupHandler) logPgClientChoice(ctx context.Context) {
	client, cerr := resolvePgClient(ctx, h.databaseURL)
	if cerr != nil {
		debuglog.Warn("backup: no usable PostgreSQL client for this server; backups and restores will fail",
			"server_major", cerr.ServerMajor, "client_majors", cerr.ClientMajors)
		return
	}
	debuglog.Info("backup: PostgreSQL client chosen",
		"server_major", client.serverMajor, "client_major", client.major, "pg_dump", client.pgDump)
}

// Response codes for a failed backup or restore, read by the dashboard.
const (
	codeBackupNoUsableClient = "backup_no_usable_client"
	codeBackupNewerPostgres  = "backup_newer_postgres"
	codeBackupFailed         = "backup_failed"
)

// backupNoClientBody is the 412 body for a failed client selection.
// OperationID is set on a backup, where the same value rides the
// backup.failed event, and absent on a restore.
type backupNoClientBody struct {
	Code         string `json:"code"`
	Error        string `json:"error"`
	ServerMajor  int    `json:"server_major"`
	ClientMajors []int  `json:"client_majors"`
	OperationID  string `json:"operation_id,omitempty"`
}

// writeNoUsableClient answers a failed client selection with its coded 412.
func writeNoUsableClient(w http.ResponseWriter, cerr *pgClientError, operationID string) {
	writeJSONStatus(w, http.StatusPreconditionFailed, backupNoClientBody{
		Code:         codeBackupNoUsableClient,
		Error:        cerr.Error(),
		ServerMajor:  cerr.ServerMajor,
		ClientMajors: cerr.ClientMajors,
		OperationID:  operationID,
	})
}

// backupFailedBody is the 500 body for a backup that failed after a client
// was chosen. OperationID matches the backup.failed event's.
type backupFailedBody struct {
	Code        string `json:"code"`
	Error       string `json:"error"`
	OperationID string `json:"operation_id"`
}

// pgArchiveMagic opens every pg_dump custom-format archive; the format version
// follows as one byte each of major, minor and revision.
const pgArchiveMagic = "PGDMP"

// errNotCustomArchive marks a file that does not start with a custom-format
// archive header.
var errNotCustomArchive = errors.New("not a pg_dump custom-format archive")

// pgArchiveVersion is a custom-format archive's format version (the revision
// byte plays no part in what a client can read).
type pgArchiveVersion struct{ major, minor byte }

func (v pgArchiveVersion) String() string { return fmt.Sprintf("%d.%d", v.major, v.minor) }

// readPgArchiveVersion reads the format version from the header of the
// archive at path: errNotCustomArchive for a short file or a wrong magic.
func readPgArchiveVersion(path string) (pgArchiveVersion, error) {
	f, err := os.Open(path) //nolint:gosec // path is the upload's temp file, created by this handler
	if err != nil {
		return pgArchiveVersion{}, err
	}
	defer f.Close() //nolint:errcheck // read-only
	header := make([]byte, len(pgArchiveMagic)+3)
	if _, err := io.ReadFull(f, header); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return pgArchiveVersion{}, errNotCustomArchive
		}
		return pgArchiveVersion{}, err
	}
	if !bytes.HasPrefix(header, []byte(pgArchiveMagic)) {
		return pgArchiveVersion{}, errNotCustomArchive
	}
	n := len(pgArchiveMagic)
	return pgArchiveVersion{major: header[n], minor: header[n+1]}, nil
}

// archiveTooNewForClient reports whether a client of the given major cannot
// read the archive: pg_dump 17 and later write format 1.16, which pg_restore 16
// and older reject.
func archiveTooNewForClient(v pgArchiveVersion, clientMajor int) bool {
	newerThan115 := v.major > 1 || (v.major == 1 && v.minor > 15)
	return newerThan115 && clientMajor <= pgClientPairedMajor
}

// restoreClient picks the client a restore runs, before any tool touches the
// upload: the header must be a custom-format archive, a client must fit the
// server, and that client must be able to read the archive's format. It writes
// the HTTP error and returns ok=false on rejection.
func (h *BackupHandler) restoreClient(ctx context.Context, w http.ResponseWriter, tmpPath string) (pgClient, bool) {
	version, err := readPgArchiveVersion(tmpPath)
	if errors.Is(err, errNotCustomArchive) {
		respondBadRequest(w, "invalid dump file: "+err.Error(), nil)
		return pgClient{}, false
	}
	if err != nil {
		respondError(w, "failed to read the uploaded dump", err, http.StatusInternalServerError)
		return pgClient{}, false
	}
	// The request's deadline may have passed while the upload was read (the
	// /api group allows 60 seconds), so the version read does not inherit it:
	// readServerVersionNum bounds itself.
	client, cerr := resolvePgClient(context.WithoutCancel(ctx), h.databaseURL)
	if cerr != nil {
		debuglog.Error("backup: restore rejected, no usable PostgreSQL client",
			"server_major", cerr.ServerMajor, "client_majors", cerr.ClientMajors)
		writeNoUsableClient(w, cerr, "")
		return pgClient{}, false
	}
	if archiveTooNewForClient(version, client.major) {
		debuglog.Warn("backup: restore rejected, archive newer than the client reads",
			"archive_version", version.String(), "client_major", client.major, "server_major", client.serverMajor)
		writeNewerPostgres(w, client.serverMajor, version)
		return pgClient{}, false
	}
	return client, true
}

// backupNewerPostgresBody is the 400 body for an archive the chosen client
// cannot read.
type backupNewerPostgresBody struct {
	Code           string `json:"code"`
	Error          string `json:"error"`
	ServerMajor    int    `json:"server_major"`
	ArchiveVersion string `json:"archive_version"`
}

// writeNewerPostgres answers an archive too new for the chosen client.
func writeNewerPostgres(w http.ResponseWriter, serverMajor int, v pgArchiveVersion) {
	writeJSONStatus(w, http.StatusBadRequest, backupNewerPostgresBody{
		Code: codeBackupNewerPostgres,
		Error: fmt.Sprintf("this dump was written by PostgreSQL 17 or newer (archive format %s), which the PostgreSQL %d client cannot read; restore it into a PostgreSQL 17 or newer server",
			v, pgClientPairedMajor),
		ServerMajor:    serverMajor,
		ArchiveVersion: v.String(),
	})
}
