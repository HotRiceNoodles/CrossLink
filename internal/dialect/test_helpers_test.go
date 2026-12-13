package dialect

import (
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/crosslink/internal/dialect/pgscratch"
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

// pgTestDSN returns the PostgreSQL connection URL from the environment.
func pgTestDSN() string {
	if dsn := os.Getenv("PG_TEST_DSN"); dsn != "" {
		return dsn
	}
	return "postgres://crosslink:crosslink_test@localhost:5433/crosslink_test_pg?sslmode=disable&timezone=UTC"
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
