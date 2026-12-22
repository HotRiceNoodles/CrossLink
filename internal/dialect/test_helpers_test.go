package dialect

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/crosslink/internal/dialect/pgscratch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// envOr returns the environment variable value or the fallback.
func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// envIntOr returns the environment variable value parsed as int, or the fallback.
func envIntOr(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

// pgTestDSN is the connection URL of the database the integration tests reset
// in place — the one PG_TEST_DBNAME names — built from the fields the dialect
// itself connects with. A test that resets through this DSN therefore resets
// the database it migrates next; reading PG_TEST_DSN here let the two drift
// apart whenever the variables named different databases.
func pgTestDSN() string {
	cfg := pgTestDBConfig()
	u := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(cfg.User, cfg.Password),
		Host:   net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
		Path:   "/" + cfg.DBName,
	}
	q := url.Values{}
	if cfg.SSLMode != "" {
		q.Set("sslmode", cfg.SSLMode)
	}
	if cfg.Timezone != "" {
		q.Set("timezone", cfg.Timezone)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// requirePGTestDSN gates the tests that reset the integration database in
// place: PG_TEST_DSN is their explicit opt-in. It has to name the same
// database as PG_TEST_DBNAME, the one they reset and migrate — a DSN pointing
// elsewhere is refused, where it used to leave the real target as the previous
// run had it.
func requirePGTestDSN(t *testing.T) {
	t.Helper()
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("需要显式提供 PG_TEST_DSN")
	}
	if named, ok := dsnDatabase(dsn); ok && named != pgTestDBConfig().DBName {
		t.Fatalf("PG_TEST_DSN names database %q but PG_TEST_DBNAME names %q: these tests reset and migrate the latter", named, pgTestDBConfig().DBName)
	}
}

// dsnDatabase is the database a postgres:// URL names. ok is false for the
// keyword=value form, which is not checked.
func dsnDatabase(dsn string) (named string, ok bool) {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return "", false
	}
	return strings.TrimPrefix(u.Path, "/"), true
}

// The reset DSN follows PG_TEST_DBNAME, never PG_TEST_DSN: on 2026-12-21 the
// two named different databases and the wipe missed the one being migrated.
func TestPgTestDSN_NamesTheDatabaseTheDialectMigrates(t *testing.T) {
	t.Setenv("PG_TEST_DSN", "postgres://ignored:ignored@localhost:5433/somewhere_else")
	t.Setenv("PG_TEST_HOST", "db.internal")
	t.Setenv("PG_TEST_PORT", "6543")
	t.Setenv("PG_TEST_USER", "someone")
	t.Setenv("PG_TEST_PASSWORD", "a secret")
	t.Setenv("PG_TEST_DBNAME", "the_integration_one")
	t.Setenv("PG_TEST_SSLMODE", "require")
	t.Setenv("PG_TEST_TIMEZONE", "Asia/Shanghai")

	u, err := url.Parse(pgTestDSN())
	require.NoError(t, err)
	assert.Equal(t, "the_integration_one", strings.TrimPrefix(u.Path, "/"))
	assert.Equal(t, "db.internal:6543", u.Host)
	assert.Equal(t, "someone", u.User.Username())
	password, set := u.User.Password()
	assert.True(t, set)
	assert.Equal(t, "a secret", password)
	assert.Equal(t, "require", u.Query().Get("sslmode"))
	assert.Equal(t, "Asia/Shanghai", u.Query().Get("timezone"))
}

func TestPgTestDSN_DefaultsAreUnchanged(t *testing.T) {
	for _, key := range []string{"PG_TEST_DSN", "PG_TEST_HOST", "PG_TEST_PORT", "PG_TEST_USER", "PG_TEST_PASSWORD", "PG_TEST_DBNAME", "PG_TEST_SSLMODE", "PG_TEST_TIMEZONE"} {
		t.Setenv(key, "")
	}
	assert.Equal(t, "postgres://crosslink:crosslink_test@localhost:5433/crosslink_test_pg?sslmode=disable&timezone=UTC", pgTestDSN())
}

func TestDSNDatabase(t *testing.T) {
	cases := map[string]struct {
		named string
		ok    bool
	}{
		"postgres://u:p@h:5432/crosslink_test_pg?sslmode=disable":  {"crosslink_test_pg", true},
		"postgresql:///crosslink_test_pg?host=/var/run/postgresql": {"crosslink_test_pg", true},
		"postgres://u:p@h:5432":                                    {"", true},
		"host=localhost dbname=crosslink_test_pg":                  {"", false},
	}
	for dsn, want := range cases {
		named, ok := dsnDatabase(dsn)
		assert.Equal(t, want.ok, ok, dsn)
		assert.Equal(t, want.named, named, dsn)
	}
}

// pgTestDBConfig builds a DBConfig for the database PG_TEST_DBNAME names on
// the test PG instance. This is the database the integration tests reset in
// place (dropAllTablesPG); a test that needs an empty database it may fill
// its own way takes scratchPG instead.
// All fields can be overridden via PG_TEST_HOST, PG_TEST_PORT,
// PG_TEST_USER, PG_TEST_PASSWORD, PG_TEST_DBNAME, PG_TEST_SSLMODE.
func pgTestDBConfig() DBConfig {
	server := pgscratch.FromEnv()
	return DBConfig{
		Driver:   "postgres",
		Host:     server.Host,
		Port:     server.Port,
		User:     server.User,
		Password: server.Password,
		DBName:   server.DBName,
		SSLMode:  server.SSLMode,
		Timezone: server.Timezone,
	}
}

// scratchPG opens an empty database of the test's own on the test PG instance,
// through the PostgreSQL dialect, and drops it when the test ends.
func scratchPG(t testing.TB) (*PostgresDialect, *gorm.DB) {
	t.Helper()
	s := pgscratch.New(t)
	dia := NewPostgresDialect(DBConfig{
		Driver:   "postgres",
		Host:     s.Config.Host,
		Port:     s.Config.Port,
		User:     s.Config.User,
		Password: s.Config.Password,
		DBName:   s.Name,
		SSLMode:  s.Config.SSLMode,
		Timezone: s.Config.Timezone,
	})
	db, err := dia.InitDB()
	if err != nil {
		t.Fatalf("connect to scratch database %s: %v", s.Name, err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return dia, db
}

// dropAllTablesPG drops all tables by recreating the public schema.
func dropAllTablesPG(t *testing.T, db *gorm.DB) {
	t.Helper()
	db.Exec("DROP SCHEMA public CASCADE")
	db.Exec("CREATE SCHEMA public")
}

// kingbaseTestDBConfig builds a DBConfig for the test KingbaseES instance.
// KingbaseES is PG-compatible and uses the same connection parameters.
func kingbaseTestDBConfig() DBConfig {
	return DBConfig{
		Driver:   "kingbasees",
		Host:     envOr("KINGBASE_TEST_HOST", "localhost"),
		Port:     envIntOr("KINGBASE_TEST_PORT", 54321),
		User:     envOr("KINGBASE_TEST_USER", "kingbase"),
		Password: envOr("KINGBASE_TEST_PASSWORD", "kingbase_test"),
		DBName:   envOr("KINGBASE_TEST_DBNAME", "crosslink_test"),
		SSLMode:  envOr("KINGBASE_TEST_SSLMODE", "disable"),
		Timezone: envOr("KINGBASE_TEST_TIMEZONE", "UTC"),
	}
}

// kingbaseTestDSN returns the KingbaseES connection URL from the environment.
func kingbaseTestDSN() string {
	if dsn := os.Getenv("KINGBASE_TEST_DSN"); dsn != "" {
		return dsn
	}
	cfg := kingbaseTestDBConfig()
	return fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=%s",
		cfg.User, cfg.Password, cfg.Host, cfg.Port, cfg.DBName, cfg.SSLMode)
}
