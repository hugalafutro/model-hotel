package config

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/hugalafutro/model-hotel/internal/debuglog"
)

// ---------------------------------------------------------------------------
// ValidateProviderURL
// ---------------------------------------------------------------------------

func TestValidateProviderURL_BlockLocalhost(t *testing.T) {
	cfg := &Config{}
	err := cfg.ValidateProviderURL("http://localhost:3000/v1")
	if err == nil {
		t.Error("expected error for localhost URL, got nil")
	}
}

func TestValidateProviderURL_BlockLocalhostHTTPS(t *testing.T) {
	cfg := &Config{}
	err := cfg.ValidateProviderURL("https://localhost:3000/v1")
	if err == nil {
		t.Error("expected error for localhost URL over HTTPS, got nil")
	}
}

func TestValidateProviderURL_Block127001(t *testing.T) {
	cfg := &Config{}
	err := cfg.ValidateProviderURL("http://127.0.0.1:8080/v1")
	if err == nil {
		t.Error("expected error for 127.0.0.1 URL, got nil")
	}
}

func TestValidateProviderURL_Block127001HTTPS(t *testing.T) {
	cfg := &Config{}
	err := cfg.ValidateProviderURL("https://127.0.0.1:8080/v1")
	if err == nil {
		t.Error("expected error for 127.0.0.1 URL over HTTPS, got nil")
	}
}

func TestValidateProviderURL_BlockIPv6Loopback(t *testing.T) {
	cfg := &Config{}
	err := cfg.ValidateProviderURL("http://[::1]:8080/v1")
	if err == nil {
		t.Error("expected error for ::1 loopback URL, got nil")
	}
}

func TestValidateProviderURL_AllowKnownProvider(t *testing.T) {
	cfg := &Config{}
	tests := []struct {
		name string
		url  string
	}{
		{"OpenAI", "https://api.openai.com/v1"},
		{"Anthropic", "https://api.anthropic.com/v1"},
		{"DeepSeek", "https://api.deepseek.com/v1"},
		{"NanoGPT", "https://api.nano-gpt.com/v1"},
		{"ZAI", "https://api.z.ai/v1"},
		{"KimiCode", "https://api.kimi.com/coding/v1"},
		{"KimiCode apex", "https://kimi.com/coding/v1"},
		{"MiniMax", "https://api.minimax.io/v1"},
		{"MiniMax apex", "https://minimax.io"},
		{"Ollama", "https://ollama.com/api"},
		{"OpenCode", "https://opencode.ai/v1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := cfg.ValidateProviderURL(tc.url)
			if err != nil {
				t.Errorf("ValidateProviderURL(%q) returned unexpected error: %v", tc.url, err)
			}
		})
	}
}

func TestValidateProviderURL_AllowKnownProviderSubdomain(t *testing.T) {
	// Use mock DNS to avoid real lookups (which take ~2s per non-existent domain)
	cfg := &Config{
		lookupIP: func(host string) ([]net.IP, error) {
			// Return a public IP to simulate successful resolution
			return []net.IP{net.ParseIP("1.2.3.4")}, nil
		},
	}
	tests := []struct {
		name string
		url  string
	}{
		{"OpenAI subdomain", "https://custom.api.openai.com/v1"},
		{"Anthropic subdomain", "https://custom.api.anthropic.com/v1"},
		{"DeepSeek subdomain", "https://proxy.api.deepseek.com/v1"},
		{"NanoGPT subdomain", "https://custom.nano-gpt.com/v1"},
		{"ZAI subdomain", "https://custom.z.ai/v1"},
		{"Ollama subdomain", "https://custom.ollama.com/v1"},
		{"OpenCode subdomain", "https://custom.opencode.ai/v1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := cfg.ValidateProviderURL(tc.url)
			if err != nil {
				t.Errorf("ValidateProviderURL(%q) returned unexpected error: %v", tc.url, err)
			}
		})
	}
}

func TestValidateProviderURL_KnownSubdomainWithRestrictiveAllowlist(t *testing.T) {
	// Subdomains of known provider domains must pass even when
	// ALLOWED_PROVIDER_HOSTS is set and does not list them: LegacyTypeFromURL
	// classifies them as first-class provider types, so creation-time
	// validation has to accept what the detector advertises.
	cfg := &Config{AllowedProviderHosts: []string{"custom-llm.example.com"}}
	tests := []struct {
		name string
		url  string
	}{
		{"Kimi subdomain", "https://gateway.kimi.com/coding/v1"},
		{"MiniMax subdomain", "https://gateway.minimax.io/v1"},
		{"ZAI subdomain", "https://custom.z.ai/v1"},
		{"DeepSeek subdomain", "https://proxy.api.deepseek.com/v1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := cfg.ValidateProviderURL(tc.url); err != nil {
				t.Errorf("ValidateProviderURL(%q) returned unexpected error: %v", tc.url, err)
			}
		})
	}
}

func TestValidateProviderURL_LookalikeDomainStillRestricted(t *testing.T) {
	// A domain merely containing a known provider name must not match the
	// suffix bypass: kimi.com.evil.com ends in evil.com, not .kimi.com.
	cfg := &Config{AllowedProviderHosts: []string{"custom-llm.example.com"}}
	err := cfg.ValidateProviderURL("https://kimi.com.evil.com/v1")
	if err == nil {
		t.Error("lookalike domain should be rejected by the allowlist")
	}

	// Same bypass check for minimax.io: minimax.io.evil.com ends in
	// evil.com, not .minimax.io.
	err = cfg.ValidateProviderURL("https://minimax.io.evil.com/v1")
	if err == nil {
		t.Error("lookalike minimax domain should be rejected by the allowlist")
	}
}

func TestValidateProviderURL_BlockUnknownWithoutAllowList(t *testing.T) {
	// When AllowedProviderHosts is empty and the host is not a known provider,
	// it should be allowed (empty allowlist means allow all)
	cfg := &Config{AllowedProviderHosts: nil}
	err := cfg.ValidateProviderURL("https://custom-llm.example.com/v1")
	if err != nil {
		t.Errorf("with empty AllowedProviderHosts, unknown hosts should be allowed, got error: %v", err)
	}
}

func TestValidateProviderURL_AllowListAllowsMatch(t *testing.T) {
	cfg := &Config{AllowedProviderHosts: []string{"custom-llm.example.com", "another.host.com"}}
	err := cfg.ValidateProviderURL("https://custom-llm.example.com/v1")
	if err != nil {
		t.Errorf("ValidateProviderURL should allow host in allowlist, got error: %v", err)
	}
}

func TestValidateProviderURL_AllowListBlocksMismatch(t *testing.T) {
	cfg := &Config{AllowedProviderHosts: []string{"custom-llm.example.com"}}
	err := cfg.ValidateProviderURL("https://evil.example.com/v1")
	if err == nil {
		t.Error("ValidateProviderURL should block host not in allowlist")
	}
}

func TestValidateProviderURL_AllowListDoesNotBlockKnownProviders(t *testing.T) {
	cfg := &Config{AllowedProviderHosts: []string{"custom-llm.example.com"}}
	// Known providers are always allowed, even if not in the allowlist
	err := cfg.ValidateProviderURL("https://api.openai.com/v1")
	if err != nil {
		t.Errorf("known provider should always be allowed, got error: %v", err)
	}
}

func TestValidateProviderURL_AllowListCaseInsensitive(t *testing.T) {
	cfg := &Config{AllowedProviderHosts: []string{"Custom-LLM.Example.COM"}}
	err := cfg.ValidateProviderURL("https://custom-llm.example.com/v1")
	if err != nil {
		t.Errorf("allowlist matching should be case-insensitive, got error: %v", err)
	}
}

func TestValidateProviderURL_InvalidURL(t *testing.T) {
	cfg := &Config{}
	err := cfg.ValidateProviderURL("://invalid")
	if err == nil {
		t.Error("expected error for invalid URL, got nil")
	}
}

func TestValidateProviderURL_EmptyHost(t *testing.T) {
	cfg := &Config{}
	err := cfg.ValidateProviderURL("http:///v1")
	if err == nil {
		t.Error("expected error for URL with empty host, got nil")
	}
}

func TestValidateProviderURL_LocalhostAllowedWhenInAllowList(t *testing.T) {
	cfg := &Config{AllowedProviderHosts: []string{"localhost"}}
	// Loopback hosts explicitly listed in ALLOWED_PROVIDER_HOSTS bypass
	// the loopback restriction so that localhost can be used as a provider
	// URL in test environments.
	err := cfg.ValidateProviderURL("https://localhost:3000/v1")
	if err != nil {
		t.Errorf("localhost should be allowed when in allowlist, got error: %v", err)
	}
}

func TestValidateProviderURL_127001AllowedWhenInAllowList(t *testing.T) {
	cfg := &Config{AllowedProviderHosts: []string{"127.0.0.1"}}
	err := cfg.ValidateProviderURL("https://127.0.0.1:3000/v1")
	if err != nil {
		t.Errorf("127.0.0.1 should be allowed when in allowlist, got error: %v", err)
	}
}

func TestValidateProviderURL_LocalhostBlockedWithoutAllowList(t *testing.T) {
	cfg := &Config{AllowedProviderHosts: nil}
	err := cfg.ValidateProviderURL("https://localhost:3000/v1")
	if err == nil {
		t.Error("localhost should be blocked when not in allowlist")
	}
}

func TestValidateProviderURL_127001BlockedWithoutAllowList(t *testing.T) {
	cfg := &Config{AllowedProviderHosts: nil}
	err := cfg.ValidateProviderURL("https://127.0.0.1:3000/v1")
	if err == nil {
		t.Error("127.0.0.1 should be blocked when not in allowlist")
	}
}

func TestValidateProviderURL_IPv6LoopbackAllowedWhenInAllowList(t *testing.T) {
	cfg := &Config{AllowedProviderHosts: []string{"::1"}}
	err := cfg.ValidateProviderURL("http://[::1]:8080/v1")
	if err != nil {
		t.Errorf("::1 should be allowed when in allowlist, got error: %v", err)
	}
}

func TestValidateProviderURL_IPv6LoopbackBlockedWithoutAllowList(t *testing.T) {
	cfg := &Config{AllowedProviderHosts: nil}
	err := cfg.ValidateProviderURL("http://[::1]:8080/v1")
	if err == nil {
		t.Error("::1 should be blocked when not in allowlist")
	}
}

// ---------------------------------------------------------------------------
// Config.Load (environment-based)
// ---------------------------------------------------------------------------

func TestLoad_RequiredDatabaseURL(t *testing.T) {
	os.Unsetenv("DATABASE_URL")
	os.Unsetenv("POSTGRES_PASSWORD")
	os.Unsetenv("MASTER_KEY")

	_, err := Load()
	if err == nil {
		t.Error("expected error when DATABASE_URL and POSTGRES_PASSWORD are missing, got nil")
	}
}

func TestLoad_RequiredMasterKey(t *testing.T) {
	os.Unsetenv("MASTER_KEY")
	os.Setenv("DATABASE_URL", "postgres://user:pass@localhost/test")
	defer os.Unsetenv("DATABASE_URL")

	_, err := Load()
	if err == nil {
		t.Error("expected error when MASTER_KEY is missing, got nil")
	}
}

func TestLoad_ConstructsDatabaseURL(t *testing.T) {
	os.Unsetenv("DATABASE_URL")
	os.Setenv("MASTER_KEY", "test-master-key-12345")
	os.Setenv("POSTGRES_USER", "myuser")
	os.Setenv("POSTGRES_PASSWORD", "mypass")
	os.Setenv("POSTGRES_HOST", "myhost")
	os.Setenv("POSTGRES_DB", "mydb")
	defer os.Unsetenv("DATABASE_URL")
	defer os.Unsetenv("MASTER_KEY")
	defer os.Unsetenv("POSTGRES_USER")
	defer os.Unsetenv("POSTGRES_PASSWORD")
	defer os.Unsetenv("POSTGRES_HOST")
	defer os.Unsetenv("POSTGRES_DB")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	expected := "postgres://myuser:mypass@myhost:5432/mydb"
	if cfg.DatabaseURL != expected {
		t.Errorf("expected constructed DATABASE_URL %q, got %q", expected, cfg.DatabaseURL)
	}
}

// A password with URL metacharacters reaches the driver escaped, so it still
// parses back to the same user, password, host and database.
func TestLoad_EscapesDatabaseCredentials(t *testing.T) {
	os.Unsetenv("DATABASE_URL")
	os.Setenv("MASTER_KEY", "test-master-key-12345")
	os.Setenv("POSTGRES_USER", "my user")
	os.Setenv("POSTGRES_PASSWORD", "p@ss/w:rd#1%")
	os.Setenv("POSTGRES_HOST", "myhost")
	os.Setenv("POSTGRES_DB", "mydb")
	defer os.Unsetenv("MASTER_KEY")
	defer os.Unsetenv("POSTGRES_USER")
	defer os.Unsetenv("POSTGRES_PASSWORD")
	defer os.Unsetenv("POSTGRES_HOST")
	defer os.Unsetenv("POSTGRES_DB")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	u, err := url.Parse(cfg.DatabaseURL)
	if err != nil {
		t.Fatalf("constructed URL does not parse: %v (%q)", err, cfg.DatabaseURL)
	}
	pass, _ := u.User.Password()
	if u.User.Username() != "my user" || pass != "p@ss/w:rd#1%" || u.Host != "myhost:5432" || u.Path != "/mydb" {
		t.Errorf("parsed back user=%q pass=%q host=%q path=%q from %q", u.User.Username(), pass, u.Host, u.Path, cfg.DatabaseURL)
	}
}

func TestLoad_DatabaseURLOverride(t *testing.T) {
	os.Setenv("DATABASE_URL", "postgres://override:pass@custom:5433/db")
	os.Setenv("MASTER_KEY", "test-master-key-12345")
	os.Setenv("POSTGRES_PASSWORD", "ignored")
	defer os.Unsetenv("DATABASE_URL")
	defer os.Unsetenv("MASTER_KEY")
	defer os.Unsetenv("POSTGRES_PASSWORD")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.DatabaseURL != "postgres://override:pass@custom:5433/db" {
		t.Errorf("DATABASE_URL should take precedence over POSTGRES_* components, got %q", cfg.DatabaseURL)
	}
}

func TestLoad_SuccessWithDefaults(t *testing.T) {
	os.Setenv("DATABASE_URL", "postgres://user:pass@localhost/test")
	os.Setenv("MASTER_KEY", "test-master-key-12345")
	defer os.Unsetenv("DATABASE_URL")
	defer os.Unsetenv("MASTER_KEY")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.Port != ":8080" {
		t.Errorf("expected default port :8080, got %q", cfg.Port)
	}
	if cfg.DatabaseURL != "postgres://user:pass@localhost/test" {
		t.Errorf("expected DATABASE_URL to be set, got %q", cfg.DatabaseURL)
	}
	if cfg.RateLimitEnabled != true {
		t.Error("expected RateLimitEnabled to default to true")
	}
	if cfg.DataDir != "./data" {
		t.Errorf("expected default DataDir ./data, got %q", cfg.DataDir)
	}
}

func TestLoad_PwnedPasswordDefaults(t *testing.T) {
	os.Setenv("DATABASE_URL", "postgres://user:pass@localhost/test")
	os.Setenv("MASTER_KEY", "test-master-key-12345")
	defer os.Unsetenv("DATABASE_URL")
	defer os.Unsetenv("MASTER_KEY")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if !cfg.PwnedPasswordCheckEnabled {
		t.Error("expected PwnedPasswordCheckEnabled to default to true")
	}
	if cfg.PwnedPasswordAPIURL != "https://api.pwnedpasswords.com" {
		t.Errorf("expected default PwnedPasswordAPIURL, got %q", cfg.PwnedPasswordAPIURL)
	}
}

func TestLoad_PwnedPasswordOverrides(t *testing.T) {
	os.Setenv("DATABASE_URL", "postgres://user:pass@localhost/test")
	os.Setenv("MASTER_KEY", "test-master-key-12345")
	os.Setenv("PWNED_PASSWORD_CHECK_ENABLED", "false")
	os.Setenv("PWNED_PASSWORD_API_URL", "http://hibp-api:8000")
	defer os.Unsetenv("DATABASE_URL")
	defer os.Unsetenv("MASTER_KEY")
	defer os.Unsetenv("PWNED_PASSWORD_CHECK_ENABLED")
	defer os.Unsetenv("PWNED_PASSWORD_API_URL")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.PwnedPasswordCheckEnabled {
		t.Error("expected PwnedPasswordCheckEnabled to be false via env")
	}
	if cfg.PwnedPasswordAPIURL != "http://hibp-api:8000" {
		t.Errorf("expected self-hosted PwnedPasswordAPIURL, got %q", cfg.PwnedPasswordAPIURL)
	}
}

func TestLoad_CustomPort(t *testing.T) {
	os.Setenv("DATABASE_URL", "postgres://user:pass@localhost/test")
	os.Setenv("MASTER_KEY", "test-master-key-12345")
	os.Setenv("PORT", ":9090")
	defer os.Unsetenv("DATABASE_URL")
	defer os.Unsetenv("MASTER_KEY")
	defer os.Unsetenv("PORT")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.Port != ":9090" {
		t.Errorf("expected port :9090, got %q", cfg.Port)
	}
}

func TestLoad_RateLimitEnabled(t *testing.T) {
	os.Setenv("DATABASE_URL", "postgres://user:pass@localhost/test")
	os.Setenv("MASTER_KEY", "test-master-key-12345")
	os.Setenv("RATE_LIMIT_ENABLED", "false")
	defer os.Unsetenv("DATABASE_URL")
	defer os.Unsetenv("MASTER_KEY")
	defer os.Unsetenv("RATE_LIMIT_ENABLED")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.RateLimitEnabled != false {
		t.Error("expected RateLimitEnabled to be false")
	}
}

func TestLoad_AllowHTTPProviders(t *testing.T) {
	os.Setenv("DATABASE_URL", "postgres://user:pass@localhost/test")
	os.Setenv("MASTER_KEY", "test-master-key-12345")
	os.Setenv("ALLOW_HTTP_PROVIDERS", "true")
	defer os.Unsetenv("DATABASE_URL")
	defer os.Unsetenv("MASTER_KEY")
	defer os.Unsetenv("ALLOW_HTTP_PROVIDERS")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.AllowHTTPProviders != true {
		t.Error("expected AllowHTTPProviders to be true")
	}
}

func TestLoad_MaxRequestSize(t *testing.T) {
	os.Setenv("DATABASE_URL", "postgres://user:pass@localhost/test")
	os.Setenv("MASTER_KEY", "test-master-key-12345")
	os.Setenv("MAX_REQUEST_SIZE", "5242880")
	defer os.Unsetenv("DATABASE_URL")
	defer os.Unsetenv("MASTER_KEY")
	defer os.Unsetenv("MAX_REQUEST_SIZE")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.MaxRequestSize != 5242880 {
		t.Errorf("expected MaxRequestSize 5242880, got %d", cfg.MaxRequestSize)
	}
}

func TestLoad_DefaultMaxRequestSize(t *testing.T) {
	os.Setenv("DATABASE_URL", "postgres://user:pass@localhost/test")
	os.Setenv("MASTER_KEY", "test-master-key-12345")
	defer os.Unsetenv("DATABASE_URL")
	defer os.Unsetenv("MASTER_KEY")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.MaxRequestSize != 50*1024*1024 {
		t.Errorf("expected default MaxRequestSize %d, got %d", 50*1024*1024, cfg.MaxRequestSize)
	}
}

// ---------------------------------------------------------------------------
// Config.String (masking)
// ---------------------------------------------------------------------------

func TestConfig_String_MasksMasterKey(t *testing.T) {
	cfg := &Config{
		Port:        ":8080",
		DatabaseURL: "postgres://user:secret@localhost/db",
		MasterKey:   "super-secret-master-key-12345",
	}
	s := cfg.String()
	// Master key and database URL are intentionally omitted from the banner.
	// Verify they don't appear in the output at all.
	if contains(s, "super-secret-master-key-12345") {
		t.Error("Config.String() must not leak the master key")
	}
	if contains(s, "secret") {
		t.Error("Config.String() must not leak the database password")
	}
}

func TestConfig_String_OmitsSensitiveURLs(t *testing.T) {
	cfg := &Config{
		Port:        ":8080",
		DatabaseURL: "postgres://admin:MyS3cret!@localhost:5432/mydb",
		MasterKey:   "test-key",
	}
	s := cfg.String()
	// Neither the database URL nor the master key should appear.
	if contains(s, "MyS3cret!") {
		t.Error("Config.String() must not leak the database password")
	}
	if contains(s, "test-key") {
		t.Error("Config.String() must not leak the master key")
	}
	if contains(s, "Database URL") {
		t.Error("Config.String() should not contain 'Database URL' row")
	}
	if contains(s, "Master Key") {
		t.Error("Config.String() should not contain 'Master Key' row")
	}
}

func TestConfig_String_LogExportStatus(t *testing.T) {
	t.Setenv("LOG_FORMAT", "json")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://collector:4318")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "")
	cfg := &Config{
		Port:         ":8080",
		MasterKey:    "k",
		MetricsToken: "super-secret-scrape-token",
	}
	s := cfg.String()

	// Status rows are present and reflect env state.
	for _, want := range []string{"Log Format", "json", "Metrics", "enabled", "OTLP Logs"} {
		if !contains(s, want) {
			t.Errorf("Config.String() should contain %q", want)
		}
	}
	// The token itself must never be printed — only its enabled/disabled status.
	if contains(s, "super-secret-scrape-token") {
		t.Error("Config.String() must not leak the METRICS_TOKEN value")
	}
}

func TestConfig_String_MetricsDisabledWithoutToken(t *testing.T) {
	t.Setenv("LOG_FORMAT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "")
	cfg := &Config{Port: ":8080", MasterKey: "k"}
	s := cfg.String()
	if !contains(s, "text") {
		t.Error("Config.String() should show Log Format 'text' by default")
	}
	if !contains(s, "disabled") {
		t.Error("Config.String() should show Metrics/OTLP 'disabled' when unconfigured")
	}
}

func TestConfig_String_ShortMasterKey(t *testing.T) {
	cfg := &Config{
		MasterKey: "abc",
	}
	s := cfg.String()
	if contains(s, "abc") {
		t.Error("Config.String() must not leak the master key")
	}
	if contains(s, "Master Key") {
		t.Error("Config.String() should not contain 'Master Key' row")
	}
}

func TestConfig_String_AdminTokenSet(t *testing.T) {
	cfg := &Config{
		AdminToken: "my-admin-token",
	}
	s := cfg.String()
	if contains(s, "my-admin-token") {
		t.Error("Config.String() should not leak admin token")
	}
	if !contains(s, "***set***") {
		t.Error("Config.String() should show ***set*** when admin token is set")
	}
}

func TestConfig_String_AdminTokenEmpty(t *testing.T) {
	cfg := &Config{
		AdminToken: "",
	}
	s := cfg.String()
	if !contains(s, "(auto-generated)") {
		t.Error("Config.String() should show (auto-generated) when admin token is empty")
	}
}

// ---------------------------------------------------------------------------
// Helper
// ---------------------------------------------------------------------------

func TestConfig_String_CORSOriginsMultiLine(t *testing.T) {
	cfg := &Config{
		Port:        ":8080",
		MasterKey:   "test-key",
		CORSOrigins: []string{"http://localhost:5173", "http://localhost:8081"},
	}
	s := cfg.String()

	// Both origins must appear on separate lines
	if !contains(s, "http://localhost:5173") {
		t.Error("first CORS origin should appear in output")
	}
	if !contains(s, "http://localhost:8081") {
		t.Error("second CORS origin should appear in output")
	}

	// They must appear on separate lines, not comma-separated on one line
	lines := strings.Split(s, "\n")
	corsLines := 0
	for _, line := range lines {
		if contains(line, "http://localhost:5173") || contains(line, "http://localhost:8081") {
			corsLines++
		}
	}
	if corsLines != 2 {
		t.Errorf("expected each CORS origin on its own line, got %d CORS lines", corsLines)
	}
}

func contains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Loopback DNS resolution test
// ---------------------------------------------------------------------------

func TestValidateProviderURL_ResolvesLoopback(t *testing.T) {
	// Create a test server to get a real reachable URL
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	// The test server URL uses 127.0.0.1, which should be blocked
	cfg := &Config{}
	err := cfg.ValidateProviderURL(server.URL)
	if err == nil {
		t.Error("httptest server URL (127.0.0.1) should be blocked by ValidateProviderURL")
	}
}

func TestValidateProviderURL_AllowsNonLocalhostCustom(t *testing.T) {
	cfg := &Config{AllowedProviderHosts: []string{"my-proxy.example.com"}}
	err := cfg.ValidateProviderURL("https://my-proxy.example.com/v1")
	if err != nil {
		t.Errorf("non-localhost, known-provider-like URL should be allowed, got error: %v", err)
	}
}

func TestValidateProviderURL_BlocksHostResolvingToPrivateIP(t *testing.T) {
	// A non-allowlisted host that resolves to a private/reserved address must be
	// rejected at creation time, mirroring the runtime SafeDialer.
	cases := []struct {
		name string
		ip   string
	}{
		{"private 10", "10.0.0.5"},
		{"link-local metadata", "169.254.169.254"},
		{"cgnat", "100.64.0.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{
				lookupIP: func(string) ([]net.IP, error) {
					return []net.IP{net.ParseIP(tc.ip)}, nil
				},
			}
			err := cfg.ValidateProviderURL("https://internal.example.com/v1")
			if err == nil {
				t.Errorf("expected host resolving to %s to be blocked", tc.ip)
			}
		})
	}
}

func TestValidateProviderURL_PrivateIPAllowedViaAllowlist(t *testing.T) {
	// The allowlist remains the documented escape hatch for internal hosts.
	cfg := &Config{
		AllowedProviderHosts: []string{"internal.example.com"},
		lookupIP: func(string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("10.0.0.5")}, nil
		},
	}
	if err := cfg.ValidateProviderURL("https://internal.example.com/v1"); err != nil {
		t.Errorf("allowlisted host must bypass the private-IP check, got: %v", err)
	}
}

func TestValidateProviderURL_HTTPSchemes(t *testing.T) {
	cfg := &Config{AllowedProviderHosts: []string{"my-proxy.example.com"}}
	// Both http and https should pass ValidateProviderURL — scheme enforcement
	// is a separate concern handled by the API handler
	err := cfg.ValidateProviderURL("http://my-proxy.example.com/v1")
	if err != nil {
		t.Errorf("http scheme should pass ValidateProviderURL (scheme check is separate), got: %v", err)
	}
	err = cfg.ValidateProviderURL("https://my-proxy.example.com/v1")
	if err != nil {
		t.Errorf("https scheme should pass ValidateProviderURL, got: %v", err)
	}
}

func TestValidateProviderURL_AllowListMultipleEntries(t *testing.T) {
	cfg := &Config{AllowedProviderHosts: []string{"host-a.com", "host-b.com", "host-c.com"}}

	for _, host := range []string{"host-a.com", "host-b.com", "host-c.com"} {
		url := "https://" + host + "/v1"
		err := cfg.ValidateProviderURL(url)
		if err != nil {
			t.Errorf("expected %q to be allowed, got error: %v", url, err)
		}
	}

	err := cfg.ValidateProviderURL("https://host-d.com/v1")
	if err == nil {
		t.Error("expected host-d.com to be blocked (not in allowlist)")
	}
}

// ---------------------------------------------------------------------------
// envNumber (int)
// ---------------------------------------------------------------------------

func TestEnvNumberInt_ValidValue(t *testing.T) {
	os.Setenv("TEST_INTASINT", "42")
	defer os.Unsetenv("TEST_INTASINT")
	result := envNumberInt("TEST_INTASINT", 0)
	if result != 42 {
		t.Errorf("expected 42, got %d", result)
	}
}

func TestEnvNumberInt_Empty(t *testing.T) {
	os.Unsetenv("TEST_INTASINT_MISSING")
	result := envNumberInt("TEST_INTASINT_MISSING", 99)
	if result != 99 {
		t.Errorf("expected default 99, got %d", result)
	}
}

func TestEnvNumberInt_InvalidString(t *testing.T) {
	os.Setenv("TEST_INTASINT", "not-a-number")
	defer os.Unsetenv("TEST_INTASINT")
	result := envNumberInt("TEST_INTASINT", 50)
	if result != 50 {
		t.Errorf("expected fallback default 50, got %d", result)
	}
}

func TestEnvNumberInt_NegativeValue(t *testing.T) {
	os.Setenv("TEST_INTASINT", "-5")
	defer os.Unsetenv("TEST_INTASINT")
	result := envNumberInt("TEST_INTASINT", 0)
	if result != -5 {
		t.Errorf("expected -5, got %d", result)
	}
}

func TestEnvNumberInt_ZeroValue(t *testing.T) {
	os.Setenv("TEST_INTASINT", "0")
	defer os.Unsetenv("TEST_INTASINT")
	result := envNumberInt("TEST_INTASINT", 10)
	if result != 0 {
		t.Errorf("expected 0, got %d", result)
	}
}

// ---------------------------------------------------------------------------
// envNumber (int32)
// ---------------------------------------------------------------------------

func TestEnvNumber32_ValidValue(t *testing.T) {
	os.Setenv("TEST_INTASINT32", "42")
	defer os.Unsetenv("TEST_INTASINT32")
	result := envNumber32("TEST_INTASINT32", 0)
	if result != 42 {
		t.Errorf("expected 42, got %d", result)
	}
}

func TestEnvNumber32_Empty(t *testing.T) {
	os.Unsetenv("TEST_INTASINT32_MISSING")
	result := envNumber32("TEST_INTASINT32_MISSING", 99)
	if result != 99 {
		t.Errorf("expected default 99, got %d", result)
	}
}

func TestEnvNumber32_InvalidString(t *testing.T) {
	os.Setenv("TEST_INTASINT32", "not-a-number")
	defer os.Unsetenv("TEST_INTASINT32")
	result := envNumber32("TEST_INTASINT32", 50)
	if result != 50 {
		t.Errorf("expected fallback default 50, got %d", result)
	}
}

func TestEnvNumber32_NegativeValue(t *testing.T) {
	os.Setenv("TEST_INTASINT32", "-5")
	defer os.Unsetenv("TEST_INTASINT32")
	result := envNumber32("TEST_INTASINT32", 0)
	if result != -5 {
		t.Errorf("expected -5, got %d", result)
	}
}

func TestEnvNumber32_Overflow(t *testing.T) {
	os.Setenv("TEST_INTASINT32", "9999999999")
	defer os.Unsetenv("TEST_INTASINT32")
	result := envNumber32("TEST_INTASINT32", 10)
	if result != 10 {
		t.Errorf("expected fallback default 10 for overflow, got %d", result)
	}
}

func TestEnvNumber32_ZeroValue(t *testing.T) {
	os.Setenv("TEST_INTASINT32", "0")
	defer os.Unsetenv("TEST_INTASINT32")
	result := envNumber32("TEST_INTASINT32", 10)
	if result != 0 {
		t.Errorf("expected 0, got %d", result)
	}
}

// ---------------------------------------------------------------------------
// BoolEnv
// ---------------------------------------------------------------------------

func TestBoolEnv_TrueValues(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  bool
	}{
		{"true", "true", true},
		{"TRUE", "TRUE", true},
		{"True", "True", true},
		{"1", "1", true},
		{"yes", "yes", true},
		{"YES", "YES", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			os.Setenv("TEST_BOOL", tc.value)
			defer os.Unsetenv("TEST_BOOL")
			result := BoolEnv("TEST_BOOL", false)
			if result != tc.want {
				t.Errorf("BoolEnv(%q) = %v, want %v", tc.value, result, tc.want)
			}
		})
	}
}

func TestBoolEnv_FalseValues(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{"false", "false"},
		{"FALSE", "FALSE"},
		{"0", "0"},
		{"no", "no"},
		{"NO", "NO"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			os.Setenv("TEST_BOOL", tc.value)
			defer os.Unsetenv("TEST_BOOL")
			result := BoolEnv("TEST_BOOL", true)
			if result != false {
				t.Errorf("BoolEnv(%q) = %v, want false", tc.value, result)
			}
		})
	}
}

func TestBoolEnv_DefaultOnEmpty(t *testing.T) {
	os.Unsetenv("TEST_BOOL_MISSING")
	result := BoolEnv("TEST_BOOL_MISSING", true)
	if result != true {
		t.Error("expected default true when env var is missing")
	}

	result = BoolEnv("TEST_BOOL_MISSING", false)
	if result != false {
		t.Error("expected default false when env var is missing")
	}
}

func TestBoolEnv_DefaultOnGarbage(t *testing.T) {
	os.Setenv("TEST_BOOL", "maybe")
	defer os.Unsetenv("TEST_BOOL")
	result := BoolEnv("TEST_BOOL", true)
	if result != true {
		t.Error("expected default value for unrecognized string")
	}
}

// A padded value is not a recognized boolean: security knobs like
// ALLOW_HTTP_PROVIDERS and DEMO_SHOW_TOKEN keep their safer default rather than
// being switched on by stray whitespace in a compose file.
func TestBoolEnv_PaddedValueKeepsDefault(t *testing.T) {
	for _, raw := range []string{" true ", "\ttrue", "true\n", " 1"} {
		os.Setenv("TEST_BOOL", raw)
		if BoolEnv("TEST_BOOL", false) {
			os.Unsetenv("TEST_BOOL")
			t.Errorf("BoolEnv(%q) = true, want the false default", raw)
		}
		os.Unsetenv("TEST_BOOL")
	}
}

// ---------------------------------------------------------------------------
// envNumber (int64)
// ---------------------------------------------------------------------------

func TestEnvNumber64_ValidInt(t *testing.T) {
	os.Setenv("TEST_INT", "42")
	defer os.Unsetenv("TEST_INT")
	result := envNumber64("TEST_INT", 0)
	if result != 42 {
		t.Errorf("expected 42, got %d", result)
	}
}

func TestEnvNumber64_Empty(t *testing.T) {
	os.Unsetenv("TEST_INT_MISSING")
	result := envNumber64("TEST_INT_MISSING", 99)
	if result != 99 {
		t.Errorf("expected default 99, got %d", result)
	}
}

func TestEnvNumber64_InvalidString(t *testing.T) {
	os.Setenv("TEST_INT", "not-a-number")
	defer os.Unsetenv("TEST_INT")
	result := envNumber64("TEST_INT", 50)
	if result != 50 {
		t.Errorf("expected fallback default 50, got %d", result)
	}
}

func TestEnvNumber64_NegativeValue(t *testing.T) {
	os.Setenv("TEST_INT", "-5")
	defer os.Unsetenv("TEST_INT")
	result := envNumber64("TEST_INT", 0)
	if result != -5 {
		t.Errorf("expected -5, got %d", result)
	}
}

// ---------------------------------------------------------------------------
// envNumber (float64)
// ---------------------------------------------------------------------------

func TestEnvNumberFloat_ValidFloat(t *testing.T) {
	os.Setenv("TEST_FLOAT", "3.14")
	defer os.Unsetenv("TEST_FLOAT")
	result := envNumberFloat("TEST_FLOAT", 0.0)
	if result != 3.14 {
		t.Errorf("expected 3.14, got %g", result)
	}
}

func TestEnvNumberFloat_Empty(t *testing.T) {
	os.Unsetenv("TEST_FLOAT_MISSING")
	result := envNumberFloat("TEST_FLOAT_MISSING", 2.5)
	if result != 2.5 {
		t.Errorf("expected default 2.5, got %g", result)
	}
}

func TestEnvNumberFloat_InvalidString(t *testing.T) {
	os.Setenv("TEST_FLOAT", "abc")
	defer os.Unsetenv("TEST_FLOAT")
	result := envNumberFloat("TEST_FLOAT", 1.0)
	if result != 1.0 {
		t.Errorf("expected fallback default 1.0, got %g", result)
	}
}

// ---------------------------------------------------------------------------
// formatCORSOrigins
// ---------------------------------------------------------------------------

func TestFormatCORSOriginRows_EmptyList(t *testing.T) {
	result := formatCORSOriginRows([]string{})
	if len(result) != 1 {
		t.Fatalf("expected 1 row for empty list, got %d", len(result))
	}
	if result[0].label != "CORS Origins" || result[0].value != "(none)" {
		t.Errorf("expected (none), got label=%q value=%q", result[0].label, result[0].value)
	}
}

func TestFormatCORSOriginRows_SingleOrigin(t *testing.T) {
	result := formatCORSOriginRows([]string{"http://localhost:5173"})
	if len(result) != 1 {
		t.Fatalf("expected 1 row, got %d", len(result))
	}
	if result[0].label != "CORS Origins" {
		t.Errorf("expected label 'CORS Origins', got %q", result[0].label)
	}
	if result[0].value != "http://localhost:5173" {
		t.Errorf("expected 'http://localhost:5173', got %q", result[0].value)
	}
}

func TestFormatCORSOriginRows_MultipleOrigins(t *testing.T) {
	origins := []string{"http://a.com", "http://b.com", "http://c.com"}
	result := formatCORSOriginRows(origins)
	if len(result) != 3 {
		t.Fatalf("expected 3 rows, got %d", len(result))
	}
	if result[0].label != "CORS Origins" {
		t.Errorf("first row label should be 'CORS Origins', got %q", result[0].label)
	}
	if result[0].value != "http://a.com" {
		t.Errorf("first row value should be 'http://a.com', got %q", result[0].value)
	}
	for i, r := range result[1:] {
		if r.label != "" {
			t.Errorf("continuation row %d label should be empty, got %q", i, r.label)
		}
	}
	if result[1].value != "http://b.com" {
		t.Errorf("second row value should be 'http://b.com', got %q", result[1].value)
	}
	if result[2].value != "http://c.com" {
		t.Errorf("third row value should be 'http://c.com', got %q", result[2].value)
	}
}

// TestConfigString_TruncatesLongCORSOrigin pins the truncation to String,
// which applies one cut to every row it prints, origins included.
func TestConfigString_TruncatesLongCORSOrigin(t *testing.T) {
	longOrigin := "http://example.com/very/long/path/that/exceeds/the/max/value/width/by/quite/a/lot"
	cfg := &Config{CORSOrigins: []string{longOrigin, "http://b.com"}}
	out := cfg.String()
	if contains(out, longOrigin) {
		t.Error("String() printed a CORS origin wider than the frame")
	}
	if !contains(out, "...") {
		t.Errorf("expected a truncation marker in:\n%s", out)
	}
	if !contains(out, "http://b.com") {
		t.Error("String() dropped the second CORS origin")
	}
}

// ---------------------------------------------------------------------------
// padRight
// ---------------------------------------------------------------------------

func TestPadRight_ShorterThanWidth(t *testing.T) {
	result := padRight("hi", 5)
	if result != "hi   " {
		t.Errorf("expected %q, got %q", "hi   ", result)
	}
}

func TestPadRight_ExactWidth(t *testing.T) {
	result := padRight("hello", 5)
	if result != "hello" {
		t.Errorf("expected %q, got %q", "hello", result)
	}
}

func TestPadRight_LongerThanWidth(t *testing.T) {
	result := padRight("hello world", 5)
	if result != "hello world" {
		t.Errorf("expected unchanged string for longer than width, got %q", result)
	}
}

// TestConfigString_MaxRequestSize pins the banner's byte rendering, which
// util.FormatBytes owns.
func TestConfigString_MaxRequestSize(t *testing.T) {
	cfg := &Config{MaxRequestSize: 50 * 1024 * 1024}
	if out := cfg.String(); !contains(out, "50.0 MB") {
		t.Errorf("expected 50.0 MB in:\n%s", out)
	}
}

// ---------------------------------------------------------------------------
// parseCORSOrigins
// ---------------------------------------------------------------------------

func TestParseCORSOrigins_EmptyString(t *testing.T) {
	result := parseCORSOrigins("")
	if len(result) != 0 {
		t.Errorf("expected empty slice for empty string, got %v", result)
	}
}

func TestParseCORSOrigins_SingleOrigin(t *testing.T) {
	result := parseCORSOrigins("http://localhost:5173")
	if len(result) != 1 {
		t.Fatalf("expected 1 origin, got %d", len(result))
	}
	if result[0] != "http://localhost:5173" {
		t.Errorf("expected 'http://localhost:5173', got %q", result[0])
	}
}

func TestParseCORSOrigins_MultipleOrigins(t *testing.T) {
	result := parseCORSOrigins("http://a.com,http://b.com,http://c.com")
	if len(result) != 3 {
		t.Fatalf("expected 3 origins, got %d", len(result))
	}
	if result[0] != "http://a.com" {
		t.Errorf("expected 'http://a.com', got %q", result[0])
	}
	if result[1] != "http://b.com" {
		t.Errorf("expected 'http://b.com', got %q", result[1])
	}
	if result[2] != "http://c.com" {
		t.Errorf("expected 'http://c.com', got %q", result[2])
	}
}

func TestParseCORSOrigins_TrimWhitespace(t *testing.T) {
	result := parseCORSOrigins("  http://a.com  ,  http://b.com  ,  http://c.com  ")
	if len(result) != 3 {
		t.Fatalf("expected 3 origins, got %d", len(result))
	}
	if result[0] != "http://a.com" {
		t.Errorf("expected trimmed 'http://a.com', got %q", result[0])
	}
	if result[1] != "http://b.com" {
		t.Errorf("expected trimmed 'http://b.com', got %q", result[1])
	}
	if result[2] != "http://c.com" {
		t.Errorf("expected trimmed 'http://c.com', got %q", result[2])
	}
}

func TestParseCORSOrigins_MixedEmptyEntries(t *testing.T) {
	result := parseCORSOrigins("http://a.com, ,http://b.com")
	if len(result) != 2 {
		t.Fatalf("expected 2 origins (empty entries filtered), got %d", len(result))
	}
	if result[0] != "http://a.com" {
		t.Errorf("expected 'http://a.com', got %q", result[0])
	}
	if result[1] != "http://b.com" {
		t.Errorf("expected 'http://b.com', got %q", result[1])
	}
}

func TestParseCORSOrigins_WildcardRemoved(t *testing.T) {
	result := parseCORSOrigins("*")
	if len(result) != 0 {
		t.Errorf("expected empty slice for wildcard, got %v", result)
	}
}

func TestParseCORSOrigins_WildcardWithOtherOrigins(t *testing.T) {
	result := parseCORSOrigins("http://a.com,*,http://b.com")
	if len(result) != 2 {
		t.Fatalf("expected 2 origins (wildcard removed), got %d", len(result))
	}
	if result[0] != "http://a.com" {
		t.Errorf("expected 'http://a.com', got %q", result[0])
	}
	if result[1] != "http://b.com" {
		t.Errorf("expected 'http://b.com', got %q", result[1])
	}
}

func TestParseCORSOrigins_DuplicatesNotRemoved(t *testing.T) {
	result := parseCORSOrigins("http://a.com,http://a.com,http://b.com")
	if len(result) != 3 {
		t.Fatalf("expected 3 origins (duplicates kept), got %d", len(result))
	}
}

func TestParseCORSOrigins_OnlyWhitespace(t *testing.T) {
	result := parseCORSOrigins("   ,   ,   ")
	if len(result) != 0 {
		t.Errorf("expected empty slice for whitespace-only, got %v", result)
	}
}

func TestGetEnvWithDefault(t *testing.T) {
	tests := []struct {
		name         string
		key          string
		envValue     string
		defaultValue string
		want         string
	}{
		{
			name:         "set_var_returns_env",
			key:          "TEST_VAR",
			envValue:     "env_value",
			defaultValue: "default_value",
			want:         "env_value",
		},
		{
			name:         "unset_var_returns_default",
			key:          "MISSING_VAR",
			envValue:     "",
			defaultValue: "default_value",
			want:         "default_value",
		},
		{
			name:         "empty_env_var_returns_default",
			key:          "EMPTY_VAR",
			envValue:     "",
			defaultValue: "default_value",
			want:         "default_value",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.envValue != "" {
				t.Setenv(tt.key, tt.envValue)
				defer t.Cleanup(func() { t.Setenv(tt.key, "") })
			}
			got := EnvOr(tt.key, tt.defaultValue)
			if got != tt.want {
				t.Errorf("EnvOr(%q, %q) = %q, want %q", tt.key, tt.defaultValue, got, tt.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Tests moved from config_coverage_test.go
// ---------------------------------------------------------------------------

// TestLoad_ALLOW_HTTP_PROVIDERS tests that ALLOW_HTTP_PROVIDERS=true sets
// AllowHTTPProviders to true, and unset defaults to false.
func TestLoad_ALLOW_HTTP_PROVIDERS(t *testing.T) {
	// Test with ALLOW_HTTP_PROVIDERS=true
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost/test")
	t.Setenv("MASTER_KEY", "test-master-key")
	t.Setenv("ALLOW_HTTP_PROVIDERS", "true")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.AllowHTTPProviders != true {
		t.Error("Expected AllowHTTPProviders=true when ALLOW_HTTP_PROVIDERS=true")
	}

	// Test with ALLOW_HTTP_PROVIDERS unset (should default to false)
	t.Setenv("ALLOW_HTTP_PROVIDERS", "")
	cfg2, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg2.AllowHTTPProviders != false {
		t.Error("Expected AllowHTTPProviders=false when ALLOW_HTTP_PROVIDERS is unset")
	}
}

// TestLoad_DEMO_READONLY tests that DEMO_READONLY=true sets DemoReadOnly,
// defaults to false when unset, and that the startup banner surfaces the flag
// only when it is enabled.
func TestLoad_DEMO_READONLY(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost/test")
	t.Setenv("MASTER_KEY", "test-master-key")
	t.Setenv("DEMO_READONLY", "true")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if !cfg.DemoReadOnly {
		t.Error("Expected DemoReadOnly=true when DEMO_READONLY=true")
	}
	if !strings.Contains(cfg.String(), "Read-Only Mode") {
		t.Error("Expected startup banner to include the Read-Only Mode row when enabled")
	}

	t.Setenv("DEMO_READONLY", "")
	cfg2, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg2.DemoReadOnly {
		t.Error("Expected DemoReadOnly=false when DEMO_READONLY is unset")
	}
	if strings.Contains(cfg2.String(), "Read-Only Mode") {
		t.Error("Expected startup banner to omit the Read-Only Mode row when disabled")
	}
}

// TestLoad_ALLOW_EMPTY_DATABASE tests that ALLOW_EMPTY_DATABASE=true sets
// AllowEmptyDatabase, defaults to false when unset, and that the startup banner
// shows the override only while it is set.
func TestLoad_ALLOW_EMPTY_DATABASE(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost/test")
	t.Setenv("MASTER_KEY", "test-master-key")
	t.Setenv("ALLOW_EMPTY_DATABASE", "true")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if !cfg.AllowEmptyDatabase {
		t.Error("Expected AllowEmptyDatabase=true when ALLOW_EMPTY_DATABASE=true")
	}
	if !strings.Contains(cfg.String(), "Allow Empty DB") {
		t.Error("Expected startup banner to include the Allow Empty DB row when set")
	}

	t.Setenv("ALLOW_EMPTY_DATABASE", "")
	cfg2, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg2.AllowEmptyDatabase {
		t.Error("Expected AllowEmptyDatabase=false when ALLOW_EMPTY_DATABASE is unset")
	}
	if strings.Contains(cfg2.String(), "Allow Empty DB") {
		t.Error("Expected startup banner to omit the Allow Empty DB row when unset")
	}
}

// TestLoad_CORS_ORIGINS tests that CORS_ORIGINS is parsed correctly with multiple entries.
func TestLoad_CORS_ORIGINS(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost/test")
	t.Setenv("MASTER_KEY", "test-master-key")
	t.Setenv("CORS_ORIGINS", "http://localhost:3000,http://localhost:5173")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if len(cfg.CORSOrigins) != 2 {
		t.Fatalf("Expected 2 CORS origins, got %d", len(cfg.CORSOrigins))
	}
	if cfg.CORSOrigins[0] != "http://localhost:3000" {
		t.Errorf("Expected first origin 'http://localhost:3000', got %q", cfg.CORSOrigins[0])
	}
	if cfg.CORSOrigins[1] != "http://localhost:5173" {
		t.Errorf("Expected second origin 'http://localhost:5173', got %q", cfg.CORSOrigins[1])
	}
}

// TestLoad_TRUSTED_PROXIES tests that TRUSTED_PROXIES is parsed correctly with multiple CIDR entries.
func TestLoad_TRUSTED_PROXIES(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost/test")
	t.Setenv("MASTER_KEY", "test-master-key")
	t.Setenv("TRUSTED_PROXIES", "10.0.0.0/8,172.16.0.0/12")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if len(cfg.TrustedProxies) != 2 {
		t.Fatalf("Expected 2 trusted proxy CIDRs, got %d", len(cfg.TrustedProxies))
	}
	// Verify the CIDRs are parsed correctly
	if !cfg.TrustedProxies[0].Contains(net.ParseIP("10.0.0.1")) {
		t.Error("First CIDR should contain 10.0.0.1")
	}
	if !cfg.TrustedProxies[1].Contains(net.ParseIP("172.16.0.1")) {
		t.Error("Second CIDR should contain 172.16.0.1")
	}
}

// TestValidateProviderURL_AllowedHosts tests that when ALLOWED_PROVIDER_HOSTS
// is set, URLs with non-allowed hosts are rejected.
func TestValidateProviderURL_AllowedHosts(t *testing.T) {
	cfg := &Config{
		AllowedProviderHosts: []string{"allowed.example.com", "another-allowed.com"},
	}

	// Test with a host not in the allowlist
	err := cfg.ValidateProviderURL("https://not-allowed.example.com/v1")
	if err == nil {
		t.Error("Expected error for host not in ALLOWED_PROVIDER_HOSTS")
	}
	if !strings.Contains(err.Error(), "is not in ALLOWED_PROVIDER_HOSTS allowlist") {
		t.Errorf("Error should mention allowlist, got: %v", err)
	}

	// Test with a host in the allowlist (should pass)
	err = cfg.ValidateProviderURL("https://allowed.example.com/v1")
	if err != nil {
		t.Errorf("Expected no error for allowed host, got: %v", err)
	}
}

// TestConfig_String_MasksFields tests that String() masks sensitive fields.
func TestConfig_String_MasksFields(t *testing.T) {
	cfg := &Config{
		Port:        ":8080",
		DatabaseURL: "postgres://user:secret-password@localhost:5432/mydb",
		MasterKey:   "super-secret-master-key",
		AdminToken:  "admin-token-value",
		DataDir:     "./data",
	}

	s := cfg.String()

	// Database password should not appear
	if strings.Contains(s, "secret-password") {
		t.Error("Config.String() must not leak the database password")
	}

	// Master key should not appear
	if strings.Contains(s, "super-secret-master-key") {
		t.Error("Config.String() must not leak the master key")
	}

	// Admin token should not appear
	if strings.Contains(s, "admin-token-value") {
		t.Error("Config.String() must not leak the admin token")
	}

	// Non-sensitive fields should appear
	if !strings.Contains(s, ":8080") {
		t.Error("Config.String() should show the port")
	}
	if !strings.Contains(s, "./data") {
		t.Error("Config.String() should show the data dir")
	}
}

// TestLoadTrustedProxies_InvalidCIDRGraceful tests that invalid CIDR entries are
// handled gracefully (logged/skipped).
func TestLoadTrustedProxies_InvalidCIDRGraceful(t *testing.T) {
	t.Setenv("TRUSTED_PROXIES", "invalid-cidr,10.0.0.0/8,also-invalid,192.168.0.0/16")

	nets := LoadTrustedProxies()
	// Should have 2 valid CIDRs (invalid ones skipped)
	if len(nets) != 2 {
		t.Fatalf("Expected 2 valid CIDRs (invalid skipped), got %d", len(nets))
	}

	// Verify the valid CIDRs are present
	if !nets[0].Contains(net.ParseIP("10.0.0.1")) {
		t.Error("First valid CIDR should contain 10.0.0.1")
	}
	if !nets[1].Contains(net.ParseIP("192.168.1.1")) {
		t.Error("Second valid CIDR should contain 192.168.1.1")
	}
}

// TestCookieSecure_DefaultsToAlways tests that COOKIE_SECURE defaults to "always"
// when unset, and that a valid explicit value ("always") is honored.
func TestCookieSecure_DefaultsToAlways(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost/test")
	t.Setenv("MASTER_KEY", "test-master-key")
	t.Setenv("COOKIE_SECURE", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.CookieSecure != "always" {
		t.Errorf("CookieSecure = %q, want always (secure-by-default)", cfg.CookieSecure)
	}

	t.Setenv("COOKIE_SECURE", "always")
	cfg2, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg2.CookieSecure != "always" {
		t.Errorf("CookieSecure = %q, want always", cfg2.CookieSecure)
	}

	t.Setenv("COOKIE_SECURE", "never")
	cfg2b, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg2b.CookieSecure != "never" {
		t.Errorf("CookieSecure = %q, want never", cfg2b.CookieSecure)
	}

	t.Setenv("COOKIE_SECURE", "auto")
	cfg2c, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg2c.CookieSecure != "auto" {
		t.Errorf("CookieSecure = %q, want auto", cfg2c.CookieSecure)
	}

	// An unrecognized value falls back to the secure-by-default "always" rather
	// than propagating garbage into the Secure() cookie attribute decision.
	t.Setenv("COOKIE_SECURE", "bogus")
	cfg3, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg3.CookieSecure != "always" {
		t.Errorf("CookieSecure = %q, want always for unrecognized value", cfg3.CookieSecure)
	}
}

func TestWeakMasterKey(t *testing.T) {
	cases := []struct {
		key  string
		weak bool
	}{
		{"", true},
		{"abc", true},
		{strings.Repeat("x", RecommendedMasterKeyLength-1), true},
		{strings.Repeat("x", RecommendedMasterKeyLength), false},
		{"Q2Fub25pY2FsIG9wZW5zc2wgcmFuZCAtYmFzZTY0IDMyIG91dA==", false}, // 44-char generator output
	}
	for _, c := range cases {
		if got := WeakMasterKey(c.key); got != c.weak {
			t.Errorf("WeakMasterKey(len %d) = %v, want %v", len(c.key), got, c.weak)
		}
	}
}

// loadRecordingHandler captures log records emitted during Load so the boot
// warning can be asserted, mirroring the Front Desk test.
type loadRecordingHandler struct {
	records []slog.Record
}

func (h *loadRecordingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *loadRecordingHandler) Handle(_ context.Context, r slog.Record) error {
	h.records = append(h.records, r)
	return nil
}
func (h *loadRecordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *loadRecordingHandler) WithGroup(string) slog.Handler      { return h }

// Load warns, and still succeeds, on a MASTER_KEY below the recommended length;
// a generator-length key boots silently.
func TestLoad_WarnsOnWeakMasterKey(t *testing.T) {
	os.Setenv("DATABASE_URL", "postgres://user:pass@localhost/test")
	defer os.Unsetenv("DATABASE_URL")
	defer os.Unsetenv("MASTER_KEY")

	rec := &loadRecordingHandler{}
	prev := slog.Default()
	debuglog.SetHandler(rec)
	t.Cleanup(func() { slog.SetDefault(prev) })

	weak := func() []slog.Record {
		var out []slog.Record
		for _, r := range rec.records {
			if r.Level == slog.LevelWarn && strings.Contains(r.Message, "MASTER_KEY is shorter than recommended") {
				out = append(out, r)
			}
		}
		return out
	}

	os.Setenv("MASTER_KEY", "hunter2")
	if _, err := Load(); err != nil {
		t.Fatalf("a weak key must still load: %v", err)
	}
	if got := weak(); len(got) != 1 {
		t.Fatalf("weak key: %d warnings, want 1", len(got))
	} else if strings.Contains(got[0].Message, "hunter2") {
		t.Error("the warning must not echo the key")
	}

	rec.records = nil
	os.Setenv("MASTER_KEY", strings.Repeat("k", RecommendedMasterKeyLength))
	if _, err := Load(); err != nil {
		t.Fatalf("strong key: %v", err)
	}
	if got := weak(); len(got) != 0 {
		t.Errorf("strong key: unexpected warning %q", got[0].Message)
	}
}

// envNumberInt, envNumber32, envNumber64 and envNumberFloat name the four
// numeric shapes envNumber is instantiated with in Load, so the tests read the
// same as the call sites.
func envNumberInt(key string, def int) int { return envNumber(key, def, strconv.Atoi) }

func envNumber32(key string, def int32) int32 { return envNumber(key, def, parseInt32) }

func envNumber64(key string, def int64) int64 { return envNumber(key, def, parseInt64) }

func envNumberFloat(key string, def float64) float64 { return envNumber(key, def, parseFloat) }

// A URL that fails to parse may carry a credential; the error keeps the
// reason and never the URL, since it reaches logs and API responses.
func TestValidateProviderURL_ParseErrorDoesNotQuoteTheURL(t *testing.T) {
	cfg := &Config{}
	err := cfg.ValidateProviderURL("http://operator:pass word@example.invalid/v1?key=querysecret")
	if err == nil {
		t.Fatal("expected a parse error")
	}
	if strings.Contains(err.Error(), "pass word") || strings.Contains(err.Error(), "querysecret") {
		t.Errorf("error quotes the URL: %s", err.Error())
	}
	if !strings.Contains(err.Error(), "invalid userinfo") {
		t.Errorf("error lost the parse reason: %s", err.Error())
	}
}

// The base URL is stored and shown in plaintext, so a credential belongs in the
// encrypted API key field. The check runs before the known-host shortcut.
func TestValidateProviderURL_RefusesCredentials(t *testing.T) {
	cfg := &Config{}
	for _, raw := range []string{
		"https://operator:secret@api.example.com/v1",
		"https://api.example.com/v1?key=secret",
		"https://api.example.com/v1?alt=json&API_KEY=secret",
		"https://api.example.com/v1?%6bey=secret",
		"https://api.openai.com/v1?token=secret",
	} {
		err := cfg.ValidateProviderURL(raw)
		if err == nil || !strings.Contains(err.Error(), "API key field") {
			t.Errorf("ValidateProviderURL(%q) = %v, want a credential refusal", raw, err)
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("ValidateProviderURL(%q) quotes the credential: %v", raw, err)
		}
	}
	// A non-credential query parameter is legitimate (Azure's api-version).
	if err := cfg.ValidateProviderURL("https://api.openai.com/v1?api-version=2024-10-21"); err != nil {
		t.Errorf("a non-credential query parameter was refused: %v", err)
	}
}

// url.Query drops a segment it cannot parse, so a credential could hide in a
// ";"-separated or badly escaped query; a fragment is stored and shown too.
func TestValidateProviderURL_RefusesQueriesItCannotRead(t *testing.T) {
	cfg := &Config{}
	for _, raw := range []string{
		"https://api.example.com/v1?a=1;key=secret",
		"https://api.example.com/v1?key=%zzsecret",
		"https://api.example.com/v1?key;=secret",
		"https://api.example.com/v1#key=secret",
	} {
		err := cfg.ValidateProviderURL(raw)
		if err == nil {
			t.Errorf("ValidateProviderURL(%q) = nil, want a refusal", raw)
			continue
		}
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("ValidateProviderURL(%q) quotes the credential: %v", raw, err)
		}
	}
	if err := ProviderURLCredentialError("https://api.example.com/v1?api-version=2024-10-21"); err != nil {
		t.Errorf("ProviderURLCredentialError refused a clean URL: %v", err)
	}
	if err := ProviderURLCredentialError("http://bad host/"); err == nil {
		t.Error("ProviderURLCredentialError accepted an unparseable URL")
	}
}
