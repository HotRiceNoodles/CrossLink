// Package pgscratch hands a test an empty database on the PostgreSQL server
// that the PG_TEST_* variables name, dropped when the test ends.
//
// The database is created and dropped over the server's maintenance database,
// so nothing else on the server is touched — the one PG_TEST_DBNAME names
// included.
//
// It imports nothing from internal/dialect, so the dialect package's own tests
// can use it; dialecttest, which opens and migrates the database with the
// product's own code, cannot be imported from there.
package pgscratch

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lib/pq"
)

// Config is the test server, read from the environment: PG_TEST_HOST,
// PG_TEST_PORT, PG_TEST_USER, PG_TEST_PASSWORD, PG_TEST_SSLMODE,
// PG_TEST_TIMEZONE, and PG_TEST_DBNAME — the database the integration tests
// reset in place. A scratch database is never that one.
type Config struct {
	Host     string
	Port     int
	User     string
	Password string
	DBName   string
	SSLMode  string
	Timezone string
}

// FromEnv reads Config; an unset variable takes the default, which is the
// server deployments/docker-compose.test.yaml starts.
func FromEnv() Config {
	return Config{
		Host:     envOr("PG_TEST_HOST", "localhost"),
		Port:     envIntOr("PG_TEST_PORT", 5433),
		User:     envOr("PG_TEST_USER", "crosslink"),
		Password: envOr("PG_TEST_PASSWORD", "crosslink_test"),
		DBName:   envOr("PG_TEST_DBNAME", "crosslink_test_pg"),
		SSLMode:  envOr("PG_TEST_SSLMODE", "disable"),
		Timezone: envOr("PG_TEST_TIMEZONE", "UTC"),
	}
}

// DB is a scratch database: empty, on the test server, gone when the test
// ends.
type DB struct {
	Name   string
	Config Config
}

// URL is the database as a postgres:// URL, for a tool that takes a
// connection string.
func (d DB) URL() string { return d.Config.url(d.Name) }

// url is a database on the server as a postgres:// URL.
func (c Config) url(dbname string) string {
	u := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(c.User, c.Password),
		Host:   net.JoinHostPort(c.Host, strconv.Itoa(c.Port)),
		Path:   "/" + dbname,
	}
	if c.SSLMode != "" {
		u.RawQuery = "sslmode=" + url.QueryEscape(c.SSLMode)
	}
	return u.String()
}

var seq atomic.Int64

// New creates an empty database on the test server. Without a reachable server
// the test is skipped, unless CL_TEST_REQUIRE_PG is set — CI sets it, so a
// broken service fails the build instead of turning every database test into
// a pass.
func New(t testing.TB) DB {
	t.Helper()
	server := FromEnv()
	control, err := sql.Open("postgres", server.url("postgres"))
	if err != nil {
		t.Fatalf("open PostgreSQL control connection: %v", err)
	}
	t.Cleanup(func() { _ = control.Close() })
	pingCtx, cancelPing := context.WithTimeout(context.Background(), 10*time.Second)
	err = control.PingContext(pingCtx)
	cancelPing()
	if err != nil {
		requireServer(t, fmt.Sprintf("PostgreSQL test server %s:%d unreachable: %v (set PG_TEST_*)", server.Host, server.Port, err))
	}

	name := fmt.Sprintf("cl_test_%d_%d", os.Getpid(), seq.Add(1))
	quoted := pq.QuoteIdentifier(name)
	if _, err := control.Exec("CREATE DATABASE " + quoted); err != nil {
		t.Fatalf("create scratch database %s: %v", name, err)
	}
	// Cleanups run last-in first-out: whatever the test opened onto the
	// database closes before the drop.
	t.Cleanup(func() {
		if _, err := control.Exec("DROP DATABASE " + quoted + " WITH (FORCE)"); err != nil {
			t.Errorf("drop scratch database %s: %v", name, err)
		}
	})
	return DB{Name: name, Config: server}
}

func requireServer(t testing.TB, msg string) {
	t.Helper()
	if v := os.Getenv("CL_TEST_REQUIRE_PG"); v == "1" || v == "true" {
		t.Fatal(msg)
	}
	t.Skip(msg)
}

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
