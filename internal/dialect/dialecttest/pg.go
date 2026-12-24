// Package dialecttest hands out databases to tests. The product runs on
// PostgreSQL only (docs/adr/005-postgresql-only-database.md); tests use it
// two ways:
//
//   - SQLite returns the dialect whose SQL shaping matches the in-memory
//     SQLite database most unit tests build with gorm.AutoMigrate. It is test
//     support and nothing else: the product never opens SQLite.
//   - PG creates a scratch PostgreSQL database and runs the real migration
//     chain on it, for tests that boot product code or must see the migrated
//     schema — AutoMigrate adds whatever columns the models declare and so
//     hides a missing migration.
//
// The tests of internal/dialect itself cannot import this package; they take
// their scratch databases from pgscratch and open them with the dialect under
// test.
package dialecttest

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/dialect/pgscratch"
	"github.com/golang-migrate/migrate/v4"
	"gorm.io/gorm"
)

// PGDB is a scratch PostgreSQL database: DB is the GORM handle, Dia the dialect
// that opened it, and Cfg the connection it was opened with (for a config file
// handed to a child process, for example).
type PGDB struct {
	DB      *gorm.DB
	Dia     dialect.Dialect
	Cfg     dialect.DBConfig
	scratch pgscratch.DB
}

// URL is the scratch database as a postgres:// URL, for a tool that takes a
// connection string.
func (p *PGDB) URL() string { return p.scratch.URL() }

// Option adjusts PG.
type Option func(*pgOptions)

type pgOptions struct {
	migrate bool
}

// NoMigrate leaves the database empty instead of running the migration chain,
// for a test that applies one migration file to a hand-built table.
func NoMigrate() Option {
	return func(o *pgOptions) { o.migrate = false }
}

// PG creates a database on the test PostgreSQL server, runs the real migration
// chain from migrations/postgres on it, and drops it when the test ends.
//
// The chain is read relative to the working directory, so a migrated database
// moves the process to the repository root: the calling test must not be
// parallel.
//
// Without a reachable server the test is skipped, unless CL_TEST_REQUIRE_PG is
// set — CI sets it, so a broken service fails the build instead of turning
// every database test into a pass.
func PG(t testing.TB, opts ...Option) *PGDB {
	t.Helper()
	options := pgOptions{migrate: true}
	for _, opt := range opts {
		opt(&options)
	}

	scratch := pgscratch.New(t)
	server := scratch.Config
	cfg := dialect.DBConfig{
		Driver:   "postgres",
		Host:     server.Host,
		Port:     server.Port,
		User:     server.User,
		Password: server.Password,
		DBName:   scratch.Name,
		SSLMode:  server.SSLMode,
		Timezone: server.Timezone,
	}
	dia := dialect.NewPostgresDialect(cfg)
	db, err := dia.InitDB()
	if err != nil {
		t.Fatalf("connect to scratch database %s: %v", scratch.Name, err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	if options.migrate {
		t.Chdir(repoRoot(t))
		if err := dia.RunMigrations(context.Background()); err != nil {
			t.Fatalf("migrate scratch database %s: %v", scratch.Name, err)
		}
	}
	return &PGDB{DB: db, Dia: dia, Cfg: cfg, scratch: scratch}
}

// Migrator is golang-migrate over the repository's migration chain, aimed at
// the scratch database: for a test that drives the chain to a version of its
// own choosing instead of taking what PG applied — take PG(NoMigrate()) and
// Migrator, then Migrate to a version, lay out rows, migrate on. It moves
// the working directory to the repository root, so the calling test must not
// be parallel.
func (p *PGDB) Migrator(t testing.TB) *migrate.Migrate {
	t.Helper()
	t.Chdir(repoRoot(t))
	m, err := migrate.New("file://migrations/postgres", p.URL())
	if err != nil {
		t.Fatalf("open the migration chain for %s: %v", p.scratch.Name, err)
	}
	t.Cleanup(func() { _, _ = m.Close() })
	return m
}

// repoRoot is the nearest directory at or above the working one that holds
// migrations/postgres: the package directory under `go test`, in the community
// tree and in the commercial merged tree alike.
func repoRoot(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "migrations", "postgres")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no migrations/postgres at or above the working directory")
		}
		dir = parent
	}
}
