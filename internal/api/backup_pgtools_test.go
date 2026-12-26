package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hugalafutro/model-hotel/internal/logtest"
)

// TestChoosePgClientMajor pins the selection rule: a server at or below 16
// takes client 16 and nothing else, a newer server the lowest client at or
// above its own major, and anything else (no fit, unknown server) fails
// closed with the server major and the candidates in the error.
func TestChoosePgClientMajor(t *testing.T) {
	sets := map[string][]int{
		"{16}":    {16},
		"{18}":    {18},
		"{16,18}": {16, 18},
		"{18,19}": {18, 19},
		"{}":      {},
	}
	// want[server][set]; 0 means an error.
	want := map[int]map[string]int{
		15: {"{16}": 16, "{18}": 0, "{16,18}": 16, "{18,19}": 0, "{}": 0},
		16: {"{16}": 16, "{18}": 0, "{16,18}": 16, "{18,19}": 0, "{}": 0},
		17: {"{16}": 0, "{18}": 18, "{16,18}": 18, "{18,19}": 18, "{}": 0},
		18: {"{16}": 0, "{18}": 18, "{16,18}": 18, "{18,19}": 18, "{}": 0},
		19: {"{16}": 0, "{18}": 0, "{16,18}": 0, "{18,19}": 19, "{}": 0},
		0:  {"{16}": 0, "{18}": 0, "{16,18}": 0, "{18,19}": 0, "{}": 0},
	}
	for server, row := range want {
		for name, wantMajor := range row {
			got, cerr := choosePgClientMajor(server, sets[name])
			if wantMajor != 0 {
				if cerr != nil || got != wantMajor {
					t.Errorf("server %d, clients %s: got %d (%v), want %d", server, name, got, cerr, wantMajor)
				}
				continue
			}
			if cerr == nil {
				t.Errorf("server %d, clients %s: got client %d, want an error", server, name, got)
				continue
			}
			if cerr.ServerMajor != server || !slices.Equal(cerr.ClientMajors, sets[name]) || cerr.ClientMajors == nil {
				t.Errorf("server %d, clients %s: error carries %d %v", server, name, cerr.ServerMajor, cerr.ClientMajors)
			}
		}
	}
	if _, cerr := choosePgClientMajor(-1, nil); cerr == nil || cerr.ServerMajor != 0 || cerr.ClientMajors == nil {
		t.Errorf("negative server: %+v, want ServerMajor 0 and an empty, non-nil list", cerr)
	}
}

// TestPgClientErrorMessages pins the client-safe sentences.
func TestPgClientErrorMessages(t *testing.T) {
	cases := []struct {
		err  pgClientError
		want string
	}{
		{pgClientError{ServerMajor: 0, ClientMajors: []int{}}, "cannot read the PostgreSQL server version, so no backup client can be chosen (no PostgreSQL client is installed)"},
		{pgClientError{ServerMajor: 19, ClientMajors: []int{16, 18}}, "no installed PostgreSQL client can back up or restore a PostgreSQL 19 server (installed clients: 16, 18)"},
	}
	for _, c := range cases {
		if got := c.err.Error(); got != c.want {
			t.Errorf("Error() = %q, want %q", got, c.want)
		}
	}
}

// TestParsePgToolMajor reads the major from --version output.
func TestParsePgToolMajor(t *testing.T) {
	for out, want := range map[string]int{
		"pg_dump (PostgreSQL) 16.16\n":                16,
		"pg_restore (PostgreSQL) 18.1":                18,
		"pg_dump (PostgreSQL) 19devel":                19,
		"pg_dump (PostgreSQL) 17.2 (Ubuntu 17.2-1)\n": 17,
		"something else entirely":                     0,
		"":                                            0,
	} {
		if got := parsePgToolMajor(out); got != want {
			t.Errorf("parsePgToolMajor(%q) = %d, want %d", out, got, want)
		}
	}
}

// writeFakeTool writes an executable script that prints a --version line for
// major, and appends a line to counter (when set) on every run.
func writeFakeTool(t *testing.T, dir, tool, major, counter string) {
	t.Helper()
	script := "#!/bin/sh\n"
	if counter != "" {
		script += "echo run >> '" + counter + "'\n"
	}
	script += "echo '" + tool + " (PostgreSQL) " + major + ".3'\n"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, tool), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestDiscoverPgClients finds the clients of both versioned layouts and of
// PATH: a directory needs both executable tools and a numeric major, the first
// layout wins a major both hold, a versioned directory wins over PATH for the
// same major, and PATH counts only when both tools report the same major.
func TestDiscoverPgClients(t *testing.T) {
	root := t.TempDir()
	alpine := pgDirLayout{prefix: filepath.Join(root, "libexec", "postgresql"), suffix: ""}
	debian := pgDirLayout{prefix: filepath.Join(root, "lib", "postgresql") + "/", suffix: "/bin"}

	for _, tool := range []string{"pg_dump", "pg_restore"} {
		writeFakeTool(t, alpine.prefix+"16", tool, "16", "")
		writeFakeTool(t, debian.prefix+"16"+debian.suffix, tool, "16", "")
		writeFakeTool(t, debian.prefix+"18"+debian.suffix, tool, "18", "")
		writeFakeTool(t, alpine.prefix+"x", tool, "20", "") // not a major
	}
	writeFakeTool(t, alpine.prefix+"15", "pg_dump", "15", "") // pg_restore missing
	writeFakeTool(t, alpine.prefix+"14", "pg_dump", "14", "")
	if err := os.WriteFile(filepath.Join(alpine.prefix+"14", "pg_restore"), []byte("not executable"), 0o644); err != nil {
		t.Fatal(err)
	}

	// PATH holds an 18 pair (shadowed by the versioned 18) for the first
	// call, then a 17 pair, then a mismatched pair.
	pathDir := filepath.Join(root, "path18")
	writeFakeTool(t, pathDir, "pg_dump", "18", "")
	writeFakeTool(t, pathDir, "pg_restore", "18", "")
	t.Setenv("PATH", pathDir)

	clients := discoverPgClients([]pgDirLayout{alpine, debian})
	if got := sortedMajors(clients); !slices.Equal(got, []int{16, 18}) {
		t.Fatalf("majors = %v, want [16 18]", got)
	}
	if c := clients[16]; c.pgDump != filepath.Join(alpine.prefix+"16", "pg_dump") || c.pgRestore != filepath.Join(alpine.prefix+"16", "pg_restore") {
		t.Errorf("client 16 = %+v, want the first layout's directory", c)
	}
	if c := clients[18]; c.pgDump != filepath.Join(debian.prefix+"18"+debian.suffix, "pg_dump") {
		t.Errorf("client 18 = %+v, want the versioned directory over PATH", c)
	}

	path17 := filepath.Join(root, "path17")
	writeFakeTool(t, path17, "pg_dump", "17", "")
	writeFakeTool(t, path17, "pg_restore", "17", "")
	t.Setenv("PATH", path17)
	clients = discoverPgClients([]pgDirLayout{alpine, debian})
	if c, ok := clients[17]; !ok || c.pgDump != filepath.Join(path17, "pg_dump") || c.pgRestore != filepath.Join(path17, "pg_restore") || c.major != 17 {
		t.Errorf("client 17 = %+v (found %v), want the PATH pair", c, ok)
	}

	mixed := filepath.Join(root, "mixed")
	writeFakeTool(t, mixed, "pg_dump", "17", "")
	writeFakeTool(t, mixed, "pg_restore", "18", "")
	t.Setenv("PATH", mixed)
	if got := sortedMajors(discoverPgClients(nil)); len(got) != 0 {
		t.Errorf("a PATH pair of different majors gave %v, want nothing", got)
	}
}

func sortedMajors(clients map[int]pgClient) []int {
	majors := make([]int, 0, len(clients))
	for m := range clients {
		majors = append(majors, m)
	}
	slices.Sort(majors)
	return majors
}

// TestPathToolMajor_CachesPerPath runs a PATH tool's --version once per
// absolute path, and reports an absent tool as major 0.
func TestPathToolMajor_CachesPerPath(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(t.TempDir(), "runs")
	writeFakeTool(t, dir, "pg_dump", "17", counter)
	t.Setenv("PATH", dir)

	for range 3 {
		abs, major := pathToolMajor("pg_dump")
		if abs != filepath.Join(dir, "pg_dump") || major != 17 {
			t.Fatalf("pathToolMajor = %q, %d; want the PATH tool at 17", abs, major)
		}
	}
	runs, err := os.ReadFile(counter)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(runs), "run"); n != 1 {
		t.Errorf("--version ran %d times, want 1", n)
	}

	t.Setenv("PATH", t.TempDir())
	if abs, major := pathToolMajor("pg_dump"); abs != "" || major != 0 {
		t.Errorf("absent tool = %q, %d; want \"\", 0", abs, major)
	}
}

// TestPathToolMajor_FailedRunNotCached re-probes a tool whose --version run
// failed, so a transient failure does not exclude it until restart.
func TestPathToolMajor_FailedRunNotCached(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran")
	// Fails on its first run, reports 17 on every run after.
	script := "#!/bin/sh\nif [ ! -e '" + marker + "' ]; then : > '" + marker + "'; exit 1; fi\necho 'pg_dump (PostgreSQL) 17.3'\n"
	if err := os.WriteFile(filepath.Join(dir, "pg_dump"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	if _, major := pathToolMajor("pg_dump"); major != 0 {
		t.Fatalf("failed run gave major %d, want 0", major)
	}
	if _, major := pathToolMajor("pg_dump"); major != 17 {
		t.Errorf("probe after a failed run gave major %d, want 17 (the failure was cached)", major)
	}
}

// TestResolvePgClient_TestServer resolves the client for the test server: the
// server major is read over the URL and the chosen client fits it.
func TestResolvePgClient_TestServer(t *testing.T) {
	if apiTestDBURL == "" {
		t.Fatal("test database not available")
	}
	num, err := readServerVersionNum(context.Background(), apiTestDBURL)
	if err != nil {
		t.Fatalf("readServerVersionNum: %v", err)
	}
	client, cerr := resolvePgClient(context.Background(), apiTestDBURL)
	if cerr != nil {
		t.Fatalf("resolvePgClient: %v", cerr)
	}
	server := pgServerMajor(num)
	if client.serverMajor != server || client.pgDump == "" || client.pgRestore == "" {
		t.Errorf("client = %+v, want both tools for server %d", client, server)
	}
	if server <= pgClientPairedMajor && client.major != pgClientPairedMajor {
		t.Errorf("server %d got client %d, want 16", server, client.major)
	}
	if server > pgClientPairedMajor && client.major < server {
		t.Errorf("server %d got older client %d", server, client.major)
	}
}

// TestLogPgClientChoice_NoUsableClient warns once at start-up when no client
// can be chosen (here: the server cannot be reached).
func TestLogPgClientChoice_NoUsableClient(t *testing.T) {
	logs := logtest.Capture(t)
	h := NewBackupHandler("postgres://invalid:invalid@127.0.0.1:1/nonexistent", t.TempDir(), &mockAdminAuth{}, nil)

	h.logPgClientChoice(context.Background())

	const msg = "backup: no usable PostgreSQL client for this server; backups and restores will fail"
	if !logs.Has(msg) {
		t.Fatalf("expected the warning %q", msg)
	}
	if got := logs.Attr(msg, "server_major"); got != int64(0) {
		t.Errorf("server_major = %v, want 0", got)
	}
}

// writeHeader writes a file holding the given bytes and returns its path.
func writeHeader(t *testing.T, b []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "upload.dump")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestReadPgArchiveVersion reads handcrafted custom-format headers.
func TestReadPgArchiveVersion(t *testing.T) {
	for _, c := range []struct {
		name string
		b    []byte
		want string
	}{
		{"pg_dump 16", []byte("PGDMP\x01\x0f\x00rest of the archive"), "1.15"},
		{"pg_dump 17 and later", []byte("PGDMP\x01\x10\x00"), "1.16"},
	} {
		v, err := readPgArchiveVersion(writeHeader(t, c.b))
		if err != nil || v.String() != c.want {
			t.Errorf("%s: got %v (%v), want %s", c.name, v, err, c.want)
		}
	}
	for name, b := range map[string][]byte{
		"wrong magic": []byte("PGDMX\x01\x0f\x00"),
		"plain SQL":   []byte("--\n-- PostgreSQL database dump\n"),
		"short file":  []byte("PGDMP\x01"),
		"empty file":  {},
	} {
		if _, err := readPgArchiveVersion(writeHeader(t, b)); !errors.Is(err, errNotCustomArchive) {
			t.Errorf("%s: err = %v, want errNotCustomArchive", name, err)
		}
	}
	if _, err := readPgArchiveVersion(filepath.Join(t.TempDir(), "missing")); err == nil || errors.Is(err, errNotCustomArchive) {
		t.Errorf("missing file: err = %v, want the open error", err)
	}
}

// TestArchiveTooNewForClient rejects a format newer than 1.15 only for a
// client at or below 16.
func TestArchiveTooNewForClient(t *testing.T) {
	for _, c := range []struct {
		v      pgArchiveVersion
		client int
		want   bool
	}{
		{pgArchiveVersion{1, 15}, 16, false},
		{pgArchiveVersion{1, 14}, 16, false},
		{pgArchiveVersion{1, 16}, 16, true},
		{pgArchiveVersion{2, 0}, 16, true},
		{pgArchiveVersion{1, 16}, 18, false},
		{pgArchiveVersion{1, 15}, 18, false},
	} {
		if got := archiveTooNewForClient(c.v, c.client); got != c.want {
			t.Errorf("archive %s, client %d: got %v, want %v", c.v, c.client, got, c.want)
		}
	}
}

// TestRestoreClient_UnreadableUpload answers 500 when the upload cannot be
// read at all (here a directory), and 400 for a file that is no archive.
func TestRestoreClient_UnreadableUpload(t *testing.T) {
	h := NewBackupHandler("postgres://invalid:invalid@127.0.0.1:1/nonexistent", t.TempDir(), &mockAdminAuth{}, nil)

	w := httptest.NewRecorder()
	if _, ok := h.restoreClient(context.Background(), w, t.TempDir()); ok || w.Code != http.StatusInternalServerError {
		t.Errorf("directory upload: ok=%v code=%d, want a 500", ok, w.Code)
	}

	w = httptest.NewRecorder()
	if _, ok := h.restoreClient(context.Background(), w, writeHeader(t, []byte("not a dump"))); ok || w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "invalid dump file: not a pg_dump custom-format archive") {
		t.Errorf("plain upload: ok=%v code=%d body=%q, want the 400", ok, w.Code, w.Body.String())
	}
}

// TestRestoreClient_SpentRequestDeadline picks the client although the
// request's deadline passed while the upload was read: a slow upload must not
// read as "no usable client".
func TestRestoreClient_SpentRequestDeadline(t *testing.T) {
	if apiTestDBURL == "" {
		t.Fatal("test database not available")
	}
	h := NewBackupHandler(apiTestDBURL, t.TempDir(), &mockAdminAuth{}, nil)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	w := httptest.NewRecorder()
	client, ok := h.restoreClient(ctx, w, writeHeader(t, []byte("PGDMP\x01\x0f\x00")))
	if !ok || client.pgRestore == "" {
		t.Errorf("ok=%v code=%d body=%q, want a client", ok, w.Code, w.Body.String())
	}
}

// TestBackupFailedPrefix names each origin in the backup.failed message.
func TestBackupFailedPrefix(t *testing.T) {
	for origin, want := range map[string]string{
		"auto":                "Scheduled backup failed",
		backupOriginFrontDesk: "Front Desk backup failed",
		"manual":              "Backup failed",
	} {
		if got := backupFailedPrefix(origin); got != want {
			t.Errorf("backupFailedPrefix(%q) = %q, want %q", origin, got, want)
		}
	}
}
