//go:build integration

package dialect

import (
	"os"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// TestPostgresMigrationContinuesAcrossOverlayGap replays the shared-DB
// incident of 2026-12-01 against a real PostgreSQL: the community chain skips
// the overlay-reserved range (106–110), and a database last migrated by an
// enterprise build sits at version 110. RunMigrations' guard must rebase to
// the chain floor and continue to the chain max — not skip, and not abort
// with "no migration found for version 110".
func TestPostgresMigrationContinuesAcrossOverlayGap(t *testing.T) {
	t.Chdir("../..") // migration files resolve relative to repo root

	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		dsn = "postgres://crosslink:crosslink_test@localhost:15433/crosslink_test_pg?sslmode=disable"
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Skipf("postgres test instance unreachable (%v)", err)
	}
	db.Exec("DROP SCHEMA public CASCADE")
	db.Exec("CREATE SCHEMA public")
	sqlDB, _ := db.DB()
	t.Cleanup(func() { _ = sqlDB.Close() })

	const dir = "migrations/postgres"
	// Overlay-reserved range: versions 106–110 belong to the commercial chain
	// and are absent here. Derive everything from the real chain so the test
	// keeps working as either side appends migrations.
	const gapFloor, gapCeiling = uint(105), uint(110) // highest chain version below the gap; gap top
	versions, err := sourceVersions(dir)
	if err != nil {
		t.Fatalf("sourceVersions: %v", err)
	}
	_, chainMax := chainBounds(versions, 0)
	if chainMax <= gapCeiling || !versions[gapFloor] {
		t.Fatal("test assumes the community chain spans the overlay gap (106–110); update the gap constants when the chains change")
	}

	// Phase 1: fresh database migrated up to the community floor below the gap.
	m, err := migrate.New("file://"+dir, dsn)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	if err := m.Migrate(gapFloor); err != nil {
		t.Fatalf("migrate to community floor %d: %v", gapFloor, err)
	}

	// Phase 2: simulate the enterprise overlay having advanced the shared
	// database through its reserved range. Force records the version without
	// running anything — exactly what foreign-chain migrations look like.
	if err := m.Force(int(gapCeiling)); err != nil {
		t.Fatalf("force gap ceiling %d: %v", gapCeiling, err)
	}

	// Phase 3: the production code path — guard + Up + invariant — must
	// continue across the gap instead of skipping.
	skip, err := skipForeignSchemaVersion(m, dir)
	if err != nil {
		t.Fatalf("skipForeignSchemaVersion: %v", err)
	}
	if skip {
		t.Fatal("guard skipped a foreign version below the chain max — must continue (regression of the 2026-12-01 503 incident)")
	}
	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("Up after rebase: %v", err)
	}
	if err := assertSchemaVersionCurrent(m, dir); err != nil {
		t.Fatalf("assertSchemaVersionCurrent: %v", err)
	}

	version, dirty, err := m.Version()
	if err != nil {
		t.Fatalf("read final version: %v", err)
	}
	if dirty {
		t.Fatalf("schema left dirty at version %d", version)
	}
	if version != chainMax {
		t.Fatalf("final version = %d, want chain max %d", version, chainMax)
	}
}
