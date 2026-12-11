package dialecttest

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestPG_MigratesTheRealChain(t *testing.T) {
	root := repoRoot(t)
	pg := PG(t)

	var version int64
	if err := pg.DB.Raw("SELECT version FROM schema_migrations").Scan(&version).Error; err != nil {
		t.Fatal(err)
	}
	if want := chainTail(t, root); version != want {
		t.Fatalf("schema version = %d, want %d (the tail of migrations/postgres)", version, want)
	}
	if !pg.DB.Migrator().HasTable("usage_logs") {
		t.Fatal("usage_logs missing: the database was not migrated")
	}
}

// The scratch database carries the connection it was opened with, so a test can
// hand the same database to product code that opens its own connection.
func TestPG_CfgAddressesTheScratchDatabase(t *testing.T) {
	pg := PG(t)

	if !strings.HasPrefix(pg.Cfg.DBName, "cl_test_") {
		t.Fatalf("scratch database named %q", pg.Cfg.DBName)
	}
	var name string
	if err := pg.DB.Raw("SELECT current_database()").Scan(&name).Error; err != nil {
		t.Fatal(err)
	}
	if name != pg.Cfg.DBName {
		t.Fatalf("connected to %q, Cfg says %q", name, pg.Cfg.DBName)
	}
}

// NoMigrate is for tests that apply one migration file themselves.
func TestPG_NoMigrateLeavesTheDatabaseEmpty(t *testing.T) {
	pg := PG(t, NoMigrate())

	if pg.DB.Migrator().HasTable("schema_migrations") {
		t.Fatal("schema_migrations exists: NoMigrate still ran the chain")
	}
}

// chainTail is the highest version number in migrations/postgres.
func chainTail(t *testing.T, root string) int64 {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "migrations", "postgres"))
	if err != nil {
		t.Fatal(err)
	}
	var tail int64
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".up.sql") {
			continue
		}
		v, err := strconv.ParseInt(strings.SplitN(name, "_", 2)[0], 10, 64)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if v > tail {
			tail = v
		}
	}
	return tail
}
