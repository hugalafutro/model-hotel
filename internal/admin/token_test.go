package admin

import (
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/google/uuid"

	"github.com/hugalafutro/model-hotel/internal/util"
)

func TestNewCreatesHashedToken(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "llm-proxy-admin-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	mgr, isNew, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	if !isNew {
		t.Error("Expected isNew=true on first creation")
	}

	token := mgr.Token()
	if token == "" {
		t.Error("Token() should return plaintext on first creation")
	}
	if len(token) != tokenLength {
		t.Errorf("Token length should be %d, got %d", tokenLength, len(token))
	}

	tokenPath := filepath.Join(tmpDir, "admin-token")
	data, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("Failed to read token file: %v", err)
	}

	if !strings.HasPrefix(string(data), sha256Prefix) {
		t.Errorf("Stored token should have %q prefix, got %q", sha256Prefix, string(data))
	}
	if string(data) == token {
		t.Error("Stored file should NOT contain the plaintext token")
	}
}

func TestValidationWithHashedToken(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "llm-proxy-admin-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	mgr, _, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	token := mgr.Token()

	if !mgr.Validate(token) {
		t.Error("Valid token should pass validation")
	}

	if mgr.Validate("wrong-token") {
		t.Error("Invalid token should fail validation")
	}

	if mgr.Validate("") {
		t.Error("Empty token should fail validation")
	}
}

func TestTokenNotShownOnReload(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "llm-proxy-admin-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	_, _, err = New(tmpDir, "")
	if err != nil {
		t.Fatalf("First New() failed: %v", err)
	}

	mgr2, isNew2, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("Second New() failed: %v", err)
	}

	if isNew2 {
		t.Error("Expected isNew=false on reload")
	}

	if mgr2.Token() != "" {
		t.Error("Token() should return empty string on reload (plaintext not available)")
	}
}

func TestValidationPersistsAcrossReload(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "llm-proxy-admin-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	mgr1, _, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("First New() failed: %v", err)
	}
	token := mgr1.Token()

	mgr2, _, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("Second New() failed: %v", err)
	}

	if !mgr2.Validate(token) {
		t.Error("Token should still validate after reload")
	}
}

func TestLegacyPlaintextMigration(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "llm-proxy-admin-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	legacyToken := "abc123def456ghi789jkl012mno345pq"
	tokenPath := filepath.Join(tmpDir, "admin-token")
	if err := os.WriteFile(tokenPath, []byte(legacyToken), 0o600); err != nil {
		t.Fatalf("Failed to write legacy token: %v", err)
	}

	mgr, isNew, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	if isNew {
		t.Error("Legacy token should not be treated as new")
	}

	if !mgr.Validate(legacyToken) {
		t.Error("Legacy token should still validate after migration")
	}

	data, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("Failed to read migrated token file: %v", err)
	}
	if !strings.HasPrefix(string(data), sha256Prefix) {
		t.Errorf("Migrated file should have %q prefix, got %q", sha256Prefix, string(data))
	}
	if len(data) != len(sha256Prefix)+64 {
		t.Errorf("Migrated file should be %d chars (prefix + hash), got %d chars", len(sha256Prefix)+64, len(data))
	}

	mgr2, _, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("Reload after migration failed: %v", err)
	}
	if !mgr2.Validate(legacyToken) {
		t.Error("Legacy token should still validate after reload post-migration")
	}
}

func TestExistingHashTokenNotMigrated(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "llm-proxy-admin-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	fakeHash := hex.EncodeToString(make([]byte, 32))
	tokenPath := filepath.Join(tmpDir, "admin-token")
	if err := os.WriteFile(tokenPath, []byte(fakeHash), 0o600); err != nil {
		t.Fatalf("Failed to write hash token: %v", err)
	}

	_, isNew, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	if isNew {
		t.Error("Existing hash token should not be treated as new")
	}

	data, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("Failed to read token file: %v", err)
	}
	if string(data) != fakeHash {
		t.Error("Existing hash token should not be modified")
	}
}

func TestRegenerationByDeletingFile(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "llm-proxy-admin-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	mgr1, _, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("First New() failed: %v", err)
	}
	oldToken := mgr1.Token()

	tokenPath := filepath.Join(tmpDir, "admin-token")
	_ = os.Remove(tokenPath)

	mgr2, isNew, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("Second New() failed: %v", err)
	}

	if !isNew {
		t.Error("Should be new after deleting token file")
	}

	newToken := mgr2.Token()
	if newToken == oldToken {
		t.Error("New token should differ from old token")
	}

	if mgr2.Validate(oldToken) {
		t.Error("Old token should not validate after regeneration")
	}
	if !mgr2.Validate(newToken) {
		t.Error("New token should validate")
	}
}

func TestNewWithExplicitToken(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "llm-proxy-admin-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	explicitToken := "my-explicit-admin-token-value"
	mgr, isNew, err := New(tmpDir, explicitToken)
	if err != nil {
		t.Fatalf("New() with explicit token failed: %v", err)
	}

	if !isNew {
		t.Error("Expected isNew=true when creating with explicit token")
	}

	if mgr.Token() != explicitToken {
		t.Errorf("Token() should return the explicit token, got %q", mgr.Token())
	}

	if !mgr.Validate(explicitToken) {
		t.Error("Explicit token should pass validation")
	}

	// Verify the file stores the hash, not the plaintext
	tokenPath := filepath.Join(tmpDir, "admin-token")
	data, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("Failed to read token file: %v", err)
	}
	if string(data) == explicitToken {
		t.Error("Stored file should NOT contain the plaintext token")
	}
	if !strings.HasPrefix(string(data), sha256Prefix) {
		t.Errorf("Stored token should have %q prefix, got %q", sha256Prefix, string(data))
	}
	if len(data) != len(sha256Prefix)+64 {
		t.Errorf("Stored token should be %d chars (prefix + 64-char hash), got %d", len(sha256Prefix)+64, len(data))
	}

	// Verify the token persists across reload (and explicit token is ignored on reload)
	mgr2, isNew2, err := New(tmpDir, "some-other-token")
	if err != nil {
		t.Fatalf("Reload New() failed: %v", err)
	}

	if isNew2 {
		t.Error("Should not be new on reload")
	}

	if !mgr2.Validate(explicitToken) {
		t.Error("Explicit token should still validate after reload")
	}

	if mgr2.Validate("some-other-token") {
		t.Error("Ignored explicit token on reload should NOT validate")
	}
}

// --- New tests for sha256: prefix format ---

func TestNewCreatesTokenWithSha256Prefix(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "llm-proxy-admin-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	mgr, _, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	tokenPath := filepath.Join(tmpDir, "admin-token")
	data, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("Failed to read token file: %v", err)
	}
	content := string(data)
	if !strings.HasPrefix(content, sha256Prefix) {
		t.Errorf("Newly created token file should start with %q, got %q", sha256Prefix, content)
	}
	if len(content) != len(sha256Prefix)+64 {
		t.Errorf("File content should be %d chars (prefix + 64-char hash), got %d", len(sha256Prefix)+64, len(content))
	}
	if !mgr.Validate(mgr.Token()) {
		t.Error("Token should validate")
	}
}

func TestSha256PrefixedFileReadAsHash(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "llm-proxy-admin-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Write a sha256: prefixed hash directly
	hashHex := hex.EncodeToString(make([]byte, 32))
	content := sha256Prefix + hashHex
	tokenPath := filepath.Join(tmpDir, "admin-token")
	if err := os.WriteFile(tokenPath, []byte(content), 0o600); err != nil {
		t.Fatalf("Failed to write token file: %v", err)
	}

	mgr, isNew, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	if isNew {
		t.Error("Prefixed hash file should not be treated as new")
	}

	// File should not be modified (not re-hashed)
	data, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("Failed to read token file: %v", err)
	}
	if string(data) != content {
		t.Errorf("File should remain unchanged, got %q", string(data))
	}

	// Token() should be empty (no plaintext available)
	if mgr.Token() != "" {
		t.Error("Token() should be empty when loading from stored hash")
	}
}

func TestLegacyBare64HexFileStillWorks(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "llm-proxy-admin-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Write a bare 64-char hex hash (legacy format, no prefix)
	hashHex := hex.EncodeToString(make([]byte, 32))
	tokenPath := filepath.Join(tmpDir, "admin-token")
	if err := os.WriteFile(tokenPath, []byte(hashHex), 0o600); err != nil {
		t.Fatalf("Failed to write token file: %v", err)
	}

	mgr, isNew, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	if isNew {
		t.Error("Legacy bare hash file should not be treated as new")
	}

	// File should not be modified (backward compat — keep as-is)
	data, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("Failed to read token file: %v", err)
	}
	if string(data) != hashHex {
		t.Error("Legacy bare hash file should not be rewritten")
	}

	// We can't validate against a known token since we don't know the plaintext,
	// but we can confirm the manager loaded the hash and Token() is empty
	if mgr.Token() != "" {
		t.Error("Token() should be empty when loading from stored hash")
	}
}

func TestValidateTokenWithPrefixedAndLegacyFormat(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "llm-proxy-admin-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Create a token, get the plaintext
	mgr1, _, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("First New() failed: %v", err)
	}
	token := mgr1.Token()

	// Read the file — should be sha256: prefixed now
	tokenPath := filepath.Join(tmpDir, "admin-token")
	data, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("Failed to read token file: %v", err)
	}
	if !strings.HasPrefix(string(data), sha256Prefix) {
		t.Fatal("Expected sha256: prefixed file from new creation")
	}

	// Validate works with sha256: prefixed format
	if !mgr1.Validate(token) {
		t.Error("Validate should work with sha256: prefixed format")
	}

	// Now simulate a legacy bare hash file: write the hash without prefix
	hashPart := string(data[len(sha256Prefix):])
	if err := os.WriteFile(tokenPath, []byte(hashPart), 0o600); err != nil {
		t.Fatalf("Failed to write legacy format: %v", err)
	}

	mgr2, _, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("Second New() failed: %v", err)
	}

	// Validate still works with legacy bare hash
	if !mgr2.Validate(token) {
		t.Error("Validate should work with legacy bare hash format")
	}
	if mgr2.Validate("wrong-token") {
		t.Error("Wrong token should not validate")
	}
}

func TestPlaintextTokenGetsHashedAndRewrittenWithPrefix(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "llm-proxy-admin-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Write a non-64-char plaintext token
	plaintext := "my-plaintext-test-token"
	tokenPath := filepath.Join(tmpDir, "admin-token")
	if err := os.WriteFile(tokenPath, []byte(plaintext), 0o600); err != nil {
		t.Fatalf("Failed to write plaintext token: %v", err)
	}

	mgr, isNew, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	if isNew {
		t.Error("Plaintext token file should not be treated as new")
	}

	data, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("Failed to read token file: %v", err)
	}
	content := string(data)
	if !strings.HasPrefix(content, sha256Prefix) {
		t.Errorf("Rewritten file should have %q prefix, got %q", sha256Prefix, content)
	}
	if len(content) != len(sha256Prefix)+64 {
		t.Errorf("Rewritten file should be %d chars, got %d", len(sha256Prefix)+64, len(content))
	}

	// Token() should be empty (plaintext not stored)
	if mgr.Token() != "" {
		t.Error("Token() should be empty after migration")
	}

	// Validate should work against the original plaintext
	if !mgr.Validate(plaintext) {
		t.Error("Original plaintext should validate after migration")
	}
}

func TestLoadOrCreateToken_ReadError(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "llm-proxy-admin-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Write a valid sha256: prefixed token file
	tokenPath := filepath.Join(tmpDir, "admin-token")
	hashHex := hex.EncodeToString(make([]byte, 32))
	if err := os.WriteFile(tokenPath, []byte(sha256Prefix+hashHex), 0o600); err != nil {
		t.Fatalf("Failed to write token file: %v", err)
	}

	// Make it unreadable
	if err := os.Chmod(tokenPath, 0o000); err != nil {
		t.Fatalf("Failed to chmod token file: %v", err)
	}
	defer func() {
		// Restore permissions for cleanup
		_ = os.Chmod(tokenPath, 0o600)
	}()

	_, _, err = New(tmpDir, "")
	if err == nil {
		t.Fatal("Expected error when token file is unreadable")
		return
	}
	if !strings.Contains(err.Error(), "failed to read token file") {
		t.Errorf("Error should contain 'failed to read token file', got: %v", err)
	}
}

func TestCreateAndSaveToken_WriteError(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "llm-proxy-admin-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Create a subdirectory and make it read-only so WriteFile fails
	// This triggers the write error path in createAndSaveToken (line 136-139)
	writeDir := filepath.Join(tmpDir, "readonly")
	if err := os.Mkdir(writeDir, 0o500); err != nil {
		t.Fatalf("Failed to create readonly dir: %v", err)
	}
	defer func() {
		// Restore permissions for cleanup
		_ = os.Chmod(writeDir, 0o700)
	}()

	// Use the readonly dir as dataDir - WriteFile will fail with EACCES
	_, _, err = New(writeDir, "test-token")
	if err == nil {
		t.Fatal("Expected error when writing to read-only directory")
		return
	}
	if !strings.Contains(err.Error(), "failed to write token file") {
		t.Errorf("Error should contain 'failed to write token file', got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Tests moved from token_coverage_test.go
// ---------------------------------------------------------------------------

// TestNew_EmptyTokenFile tests that when admin-token file exists but is empty,
// it should be treated as "not found" and create a new token.
func TestNew_EmptyTokenFile(t *testing.T) {
	tmpDir := t.TempDir()
	tokenPath := filepath.Join(tmpDir, "admin-token")

	// Write an empty file
	if err := os.WriteFile(tokenPath, []byte(""), 0o600); err != nil {
		t.Fatalf("Failed to write empty token file: %v", err)
	}

	mgr, isNew, err := New(tmpDir, "")
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	if !isNew {
		t.Error("Expected isNew=true when token file is empty")
	}

	token := mgr.Token()
	if token == "" {
		t.Error("Token() should return generated plaintext token")
	}
	if len(token) != tokenLength {
		t.Errorf("Token length should be %d, got %d", tokenLength, len(token))
	}
}

// TestNew_MkdirAllFails tests that New returns error when data dir cannot be created.
func TestNew_MkdirAllFails(t *testing.T) {
	// Create a temp file (not a directory)
	tmpFile, err := os.CreateTemp("", "not-a-dir")
	if err != nil {
		t.Fatalf("Failed to create temp file: %v", err)
	}
	tmpFilePath := tmpFile.Name()
	if err := tmpFile.Close(); err != nil {
		t.Fatalf("Failed to close temp file: %v", err)
	}
	defer func() {
		_ = os.Remove(tmpFilePath)
	}()

	// Try to create a subdirectory inside the file (should fail)
	subdirPath := filepath.Join(tmpFilePath, "subdir")
	_, _, err = New(subdirPath, "")
	if err == nil {
		t.Fatal("Expected error when data dir cannot be created")
		return
	}
	if !strings.Contains(err.Error(), "failed to create data directory") {
		t.Errorf("Error should contain 'failed to create data directory', got: %v", err)
	}
}

// TestLoadOrCreateToken_PlaintextMigrationWriteFails tests the plaintext migration
// path when WriteFile fails due to permission issues.
func TestLoadOrCreateToken_PlaintextMigrationWriteFails(t *testing.T) {
	tmpDir := t.TempDir()
	tokenPath := filepath.Join(tmpDir, "admin-token")

	// Write a plaintext token (not 64 chars, so it triggers migration)
	plaintextToken := "my-plaintext-token"
	if err := os.WriteFile(tokenPath, []byte(plaintextToken), 0o600); err != nil {
		t.Fatalf("Failed to write plaintext token: %v", err)
	}

	// Make the directory read-only so the migration's atomic temp-file write
	// fails. The write goes to a temp sibling + rename, so a read-only file
	// alone would simply be overwritten — the directory is the real failure
	// surface for an atomic write.
	if err := os.Chmod(tmpDir, 0o500); err != nil {
		t.Fatalf("Failed to make dir read-only: %v", err)
	}
	defer func() {
		// Restore permissions for cleanup
		_ = os.Chmod(tmpDir, 0o700)
	}()

	_, _, err := New(tmpDir, "")
	if err == nil {
		t.Fatal("Expected error when migration write fails")
		return
	}
	if !strings.Contains(err.Error(), "failed to migrate token file") {
		t.Errorf("Error should contain 'failed to migrate token file', got: %v", err)
	}
}

// TestGenerateToken_DeterministicLength verifies that generateToken always
// returns exactly tokenLength (32) characters.
func TestGenerateToken_DeterministicLength(t *testing.T) {
	tmpDir := t.TempDir()
	mgr, err := newManagerForTest(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create manager: %v", err)
	}

	// Call generateToken multiple times and verify length
	for i := range 10 {
		token, err := mgr.generateToken()
		if err != nil {
			t.Fatalf("generateToken() failed: %v", err)
		}
		if len(token) != tokenLength {
			t.Errorf("generateToken() iteration %d: length should be %d, got %d", i, tokenLength, len(token))
		}
	}
}

// TestGenerateToken_IsHexString verifies that generateToken returns only
// hexadecimal characters by checking the token derives from SHA-256 output.
func TestGenerateToken_IsHexString(t *testing.T) {
	tmpDir := t.TempDir()
	mgr, err := newManagerForTest(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create manager: %v", err)
	}

	for i := range 5 {
		token, err := mgr.generateToken()
		if err != nil {
			t.Fatalf("generateToken() failed: %v", err)
		}
		for _, c := range token {
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				t.Errorf("generateToken() iteration %d: token %q contains non-hex char %c", i, token, c)
			}
		}
	}
}

// newManagerForTest creates a Manager without calling New() to allow
// direct testing of unexported methods.
func newManagerForTest(dataDir string) (*Manager, error) {
	return &Manager{dataDir: dataDir}, nil
}

// TestMalformedStoredHashFailsStartup covers both persisted forms holding a
// value that is not a SHA-256 digest. Such a file can never authenticate a
// caller, so accepting it at startup would lock the dashboard out with no
// diagnosis anywhere.
func TestMalformedStoredHashFailsStartup(t *testing.T) {
	cases := map[string]string{
		"prefixed too short":     sha256Prefix + "deadbeef",
		"prefixed not hex":       sha256Prefix + strings.Repeat("z", 64),
		"prefixed empty":         sha256Prefix,
		"legacy 64 chars nonhex": strings.Repeat("g", 64),
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			tmpDir := t.TempDir()
			tokenPath := filepath.Join(tmpDir, "admin-token")
			if err := os.WriteFile(tokenPath, []byte(content), 0o600); err != nil {
				t.Fatalf("write token file: %v", err)
			}
			if _, _, err := New(tmpDir, ""); err == nil {
				t.Fatal("New() accepted a token file that can never authenticate")
			}
		})
	}
}

// Regression pin: a restarted process keeps only the token's hash, so the
// log masker had no plaintext to hold and an admin token leaking into a log
// line went out unmasked. The first request Validate accepts supplies it.
func TestValidate_HoldsTheAcceptedTokenForTheLogMasker(t *testing.T) {
	dir := t.TempDir()
	// Unique per run: the held set is process-lifetime.
	token := "steady-state-admin-" + uuid.NewString()
	if err := os.WriteFile(filepath.Join(dir, "admin-token"), []byte(sha256Prefix+util.SHA256Hex(token)), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr, _, err := New(dir, "")
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	if got := util.MaskCredentials(nil, "leak "+token); got != "leak "+token {
		t.Fatalf("the token was held before any request proved it: %q", got)
	}
	if mgr.Validate("wrong-" + token) {
		t.Fatal("a wrong token validated")
	}
	if !mgr.Validate(token) {
		t.Fatal("the stored token did not validate")
	}
	if got := util.MaskCredentials(nil, "leak "+token); got != "leak [redacted]" {
		t.Fatalf("an accepted token was not masked afterwards: %q", got)
	}
}

// On first boot the plaintext exists in New, so it is held from startup.
func TestNew_HoldsTheFirstBootTokenForTheLogMasker(t *testing.T) {
	token := "first-boot-admin-" + uuid.NewString()
	if _, _, err := New(t.TempDir(), token); err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	if got := util.MaskCredentials(nil, "leak "+token); got != "leak [redacted]" {
		t.Fatalf("the first-boot token was not held: %q", got)
	}
}

// Regression pin: held was set even when HoldSecret ignored a token under
// CredentialMinLen, so nothing was held and nothing ever retried. held now
// follows what HoldSecret reports, and each accepted request tries again.
func TestValidate_ShortTokenIsNotMarkedHeld(t *testing.T) {
	const short = "tiny123" // under util.CredentialMinLen
	mgr, _, err := New(t.TempDir(), short)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	if mgr.held.Load() {
		t.Fatal("a token too short to hold was marked held")
	}
	for range 2 {
		if !mgr.Validate(short) {
			t.Fatal("the short token did not validate")
		}
		if mgr.held.Load() {
			t.Fatal("Validate marked a token it could not hold as held")
		}
	}
}

// On a restart the file keeps only the hash; an ADMIN_TOKEN that matches it
// is the plaintext, so it is held from startup. One that does not match is
// still held (it is a secret) but leaves Validate to supply the real token.
func TestNew_RestartHoldsAMatchingAdminToken(t *testing.T) {
	token := "restart-admin-" + uuid.NewString()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "admin-token"), []byte(sha256Prefix+util.SHA256Hex(token)), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr, _, err := New(dir, token)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	if !mgr.held.Load() {
		t.Fatal("a matching ADMIN_TOKEN on restart was not marked held")
	}
	if got := util.MaskCredentials(nil, "leak "+token); got != "leak [redacted]" {
		t.Fatalf("the matching ADMIN_TOKEN was not held: %q", got)
	}
	other, _, err := New(dir, "stale-env-"+uuid.NewString())
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	if other.held.Load() {
		t.Fatal("an ADMIN_TOKEN that does not match the file was taken for the token")
	}
}

// Every failure after the temp file is opened removes it, so a failed write
// never leaves an "admin-token.tmp" behind. The temp path is pointed at a
// device through a symlink to fail the write (/dev/full answers ENOSPC) and
// the fsync (/dev/null refuses it with EINVAL), and the target is a directory
// to fail the rename. os.Remove takes the symlink, never the device.
func TestWriteTokenFileAtomic_FailureRemovesTempFile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(t *testing.T, path string)
		wantErr error
	}{
		{"write fails", func(t *testing.T, path string) {
			if err := os.Symlink("/dev/full", path+".tmp"); err != nil {
				t.Fatal(err)
			}
		}, syscall.ENOSPC},
		{"sync fails", func(t *testing.T, path string) {
			if err := os.Symlink("/dev/null", path+".tmp"); err != nil {
				t.Fatal(err)
			}
		}, syscall.EINVAL},
		{"rename fails", func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}, syscall.EEXIST},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "admin-token")
			tc.setup(t, path)

			err := writeTokenFileAtomic(path, []byte("hash"))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("writeTokenFileAtomic error = %v, want %v", err, tc.wantErr)
			}
			if _, err := os.Lstat(path + ".tmp"); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("temp file left behind after the failure (lstat err %v)", err)
			}
		})
	}
}

// The folder sync that makes the admin-token rename durable reports what the
// kernel answers: nothing for a folder on a real file system, the open error for
// a folder that is not there, and the fsync error where the file system has no
// fsync for folders (/proc answers EINVAL).
func TestSyncDir(t *testing.T) {
	if err := syncDir(t.TempDir()); err != nil {
		t.Errorf("syncDir on a temp folder = %v, want nil", err)
	}
	if err := syncDir(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("syncDir on a missing folder = %v, want fs.ErrNotExist", err)
	}
	if err := syncDir("/proc"); !errors.Is(err, syscall.EINVAL) {
		t.Errorf("syncDir on /proc = %v, want EINVAL", err)
	}
}

// TestTokenFileExists covers the startup guard's signal: any admin-token entry
// counts as a previous start (also an empty file or a dangling symbolic link),
// a missing one does not, and a status error other than "does not exist" is
// returned to the caller.
func TestTokenFileExists(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		got, err := TokenFileExists(t.TempDir())
		if err != nil || got {
			t.Fatalf("TokenFileExists() = %v, %v; want false, nil", got, err)
		}
	})

	t.Run("empty", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "admin-token"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := TokenFileExists(dir)
		if err != nil || !got {
			t.Fatalf("TokenFileExists() = %v, %v; want true, nil", got, err)
		}
	})

	t.Run("dangling symlink", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Symlink(filepath.Join(dir, "gone"), filepath.Join(dir, "admin-token")); err != nil {
			t.Fatal(err)
		}
		got, err := TokenFileExists(dir)
		if err != nil || !got {
			t.Fatalf("TokenFileExists() = %v, %v; want true, nil", got, err)
		}
	})

	t.Run("present", func(t *testing.T) {
		dir := t.TempDir()
		if _, _, err := New(dir, ""); err != nil {
			t.Fatal(err)
		}
		got, err := TokenFileExists(dir)
		if err != nil || !got {
			t.Fatalf("TokenFileExists() = %v, %v; want true, nil", got, err)
		}
	})

	t.Run("stat error", func(t *testing.T) {
		// A data directory that is a regular file makes the stat fail with
		// ENOTDIR, which is not "does not exist".
		notDir := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := TokenFileExists(notDir)
		if !errors.Is(err, syscall.ENOTDIR) || got {
			t.Fatalf("TokenFileExists() = %v, %v; want false, ENOTDIR", got, err)
		}
	})
}
