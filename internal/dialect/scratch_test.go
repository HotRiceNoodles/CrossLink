package dialect

import (
	"testing"

	"github.com/crosslink/internal/dialect/pgscratch"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// scratchPG hands a test a scratch PostgreSQL database with the dialect wired
// to it: a PostgresDialect pointed at a pgscratch.DB (created and dropped by
// pgscratch around the test). Tests that only need a migrated database use
// dialecttest.PG instead; scratchPG lives in the dialect package so the
// dialect's own tests can reach the concrete PostgresDialect (MigrationDir,
// dsnURL for golang-migrate) without an import cycle.
//
// Requires the test PostgreSQL server (deployments/docker-compose.test.yaml,
// PG_TEST_* variables); pgscratch skips the whole test when it is not
// reachable unless CL_TEST_REQUIRE_PG demands it.
func scratchPG(t *testing.T) (*PostgresDialect, *gorm.DB) {
	t.Helper()
	scratch := pgscratch.New(t)
	cfg := DBConfig{
		Driver:   "postgres",
		Host:     scratch.Config.Host,
		Port:     scratch.Config.Port,
		User:     scratch.Config.User,
		Password: scratch.Config.Password,
		DBName:   scratch.Name,
		SSLMode:  scratch.Config.SSLMode,
		Timezone: "UTC",
	}
	dia := NewPostgresDialect(cfg)
	gdb, err := gorm.Open(postgres.Open(dia.dsn()), gormRuntimeConfig())
	if err != nil {
		t.Fatalf("open scratch database %s: %v", scratch.Name, err)
	}
	t.Cleanup(func() {
		if sqlDB, err := gdb.DB(); err == nil {
			_ = sqlDB.Close() // Windows: an open handle locks the scratch DROP
		}
	})
	return dia, gdb
}
