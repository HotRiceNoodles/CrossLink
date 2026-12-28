package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The API docs switch defaults to off (the endpoints answer anyone; since
// 2026-12-28 an instance publishes its API contract only when asked to),
// CL_APIDOCS_ENABLED is honored env-only, a set-but-empty variable leaves the
// default alone, and a value that is not a boolean fails Load instead of
// being guessed at.
func TestLoad_APIDocsSwitch(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(""), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.APIDocs.Enabled {
		t.Error("apidocs.enabled default = true, want false")
	}

	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"true", true},
		{"1", true},
		{"false", false},
		{"0", false},
		{"", false},
	} {
		t.Run("CL_APIDOCS_ENABLED="+tc.value, func(t *testing.T) {
			t.Setenv("CL_APIDOCS_ENABLED", tc.value)
			cfg, err := Load(dir)
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if cfg.APIDocs.Enabled != tc.want {
				t.Fatalf("apidocs.enabled = %v, want %v", cfg.APIDocs.Enabled, tc.want)
			}
		})
	}

	t.Setenv("CL_APIDOCS_ENABLED", "off")
	if _, err := Load(dir); err == nil {
		t.Fatal("CL_APIDOCS_ENABLED=off must fail Load with a decode error, not be guessed at")
	}
}

func TestLoad_Defaults(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfgPath, []byte(""), 0644)

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Server.Port != 8080 {
		t.Errorf("default port = %d, want 8080", cfg.Server.Port)
	}
	if cfg.Logging.Level != "info" {
		t.Errorf("default logging.level = %q, want %q", cfg.Logging.Level, "info")
	}
	if cfg.Logging.Format != "json" {
		t.Errorf("default logging.format = %q, want %q", cfg.Logging.Format, "json")
	}
	if cfg.RateLimit.RPM != 0 {
		t.Errorf("default rpm = %d, want 0 (disabled)", cfg.RateLimit.RPM)
	}
	if cfg.RateLimit.TPM != 0 {
		t.Errorf("default tpm = %d, want 0 (disabled)", cfg.RateLimit.TPM)
	}
	if cfg.Admin.TokenExpiry != 24 {
		t.Errorf("default token_expiry = %d, want 24", cfg.Admin.TokenExpiry)
	}
	if cfg.Database.Host != "localhost" {
		t.Errorf("default db host = %q, want localhost", cfg.Database.Host)
	}
	if cfg.Redis.Port != 6379 {
		t.Errorf("default redis port = %d, want 6379", cfg.Redis.Port)
	}
	// The fallback engine's own constant is 30s; a deployment that sets
	// nothing must still get the documented 180s — reasoning models routinely
	// run past 30s on non-streaming calls.
	if cfg.Gateway.ProviderTimeout != 180*time.Second {
		t.Errorf("default gateway.provider_timeout = %v, want 180s", cfg.Gateway.ProviderTimeout)
	}
}

func TestLoad_YAMLOverride(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `
server:
  port: 9090
logging:
  level: debug
  format: text
rate_limit:
  rpm: 120
  tpm: 200000
admin:
  username: superadmin
`
	os.WriteFile(cfgPath, []byte(content), 0644)

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Server.Port != 9090 {
		t.Errorf("port = %d, want 9090", cfg.Server.Port)
	}
	if cfg.Logging.Level != "debug" {
		t.Errorf("level = %q, want debug", cfg.Logging.Level)
	}
	if cfg.Logging.Format != "text" {
		t.Errorf("format = %q, want text", cfg.Logging.Format)
	}
	if cfg.RateLimit.RPM != 120 {
		t.Errorf("rpm = %d, want 120", cfg.RateLimit.RPM)
	}
	if cfg.RateLimit.TPM != 200000 {
		t.Errorf("tpm = %d, want 200000", cfg.RateLimit.TPM)
	}
	if cfg.Admin.Username != "superadmin" {
		t.Errorf("admin username = %q, want superadmin", cfg.Admin.Username)
	}
	// Unchanged defaults
	if cfg.Redis.Port != 6379 {
		t.Errorf("redis port = %d, want default 6379", cfg.Redis.Port)
	}
}

func TestLoad_MissingFile(t *testing.T) {
	cfg, err := Load("/nonexistent/path")
	if err != nil {
		t.Fatalf("Load() with missing file should not error, got: %v", err)
	}
	if cfg == nil {
		t.Fatal("expected non-nil config with defaults")
	}
	if cfg.Server.Port != 8080 {
		t.Errorf("default port = %d, want 8080", cfg.Server.Port)
	}
}

func TestDSN(t *testing.T) {
	d := DatabaseConfig{
		Driver:   "postgres",
		Host:     "db.example.com",
		Port:     5433,
		User:     "testuser",
		Password: "secret",
		DBName:   "testdb",
		SSLMode:  "require",
	}
	expected := "host=db.example.com port=5433 user=testuser password=secret dbname=testdb sslmode=require"
	if d.DSN() != expected {
		t.Errorf("DSN() = %q, want %q", d.DSN(), expected)
	}
}

func TestDSNURL(t *testing.T) {
	d := DatabaseConfig{
		Driver:   "postgres",
		Host:     "db.example.com",
		Port:     5433,
		User:     "testuser",
		Password: "s@cr!t",
		DBName:   "testdb",
		SSLMode:  "require",
	}
	expected := "postgres://testuser:s%40cr%21t@db.example.com:5433/testdb?sslmode=require"
	// url.UserPassword properly encodes @ and ! in the password for userinfo
	if d.DSNURL() != expected {
		t.Errorf("DSNURL() = %q, want %q", d.DSNURL(), expected)
	}
}

func TestRedisAddr(t *testing.T) {
	r := RedisConfig{Host: "redis.example.com", Port: 6380}
	if r.Addr() != "redis.example.com:6380" {
		t.Errorf("Addr() = %q, want redis.example.com:6380", r.Addr())
	}
}
