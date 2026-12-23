package dialect

import (
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/pgscratch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testKingbaseDialect() *KingbaseDialect {
	return NewKingbaseDialect(DBConfig{
		Driver:   "kingbasees",
		Host:     "localhost",
		Port:     54321,
		User:     "kingbase",
		Password: "test",
		DBName:   "crosslink",
		SSLMode:  "disable",
	})
}

func TestKingbaseDialect_Identity(t *testing.T) {
	d := testKingbaseDialect()
	assert.Equal(t, "kingbase", d.Name())
	assert.Equal(t, "migrations/postgres", d.MigrationDir())
}

func TestKingbaseDialect_Capabilities(t *testing.T) {
	d := testKingbaseDialect()
	cap := d.Capabilities()
	assert.True(t, cap.PartialIndex, "KingbaseES should support partial indexes")
	assert.Equal(t, 100, cap.ConcurrentWrites)
	assert.True(t, cap.AdvisoryLock, "KingbaseES should support advisory locks")
}

func TestKingbaseDialect_PoolConfig(t *testing.T) {
	d := testKingbaseDialect()
	pool := d.PoolConfig()
	assert.Equal(t, 60, pool.MaxOpenConns)
	assert.Equal(t, 60, pool.MaxIdleConns)
}

func TestKingbaseDialect_PartitionSupport(t *testing.T) {
	d := testKingbaseDialect()
	assert.Equal(t, PartitionNative, d.PartitionSupport())
}

func TestKingbaseDialect_SQLHelpers(t *testing.T) {
	d := testKingbaseDialect()

	// DateTrunc — should produce same SQL as PG
	assert.Equal(t, "date_trunc('day', created_at)", d.DateTrunc("day", "created_at"))
	assert.Equal(t, "date_trunc('hour', created_at)", d.DateTrunc("hour", "created_at"))

	// DateFormat — same as PG
	assert.Equal(t, "TO_CHAR(created_at, 'YYYY-MM')", d.DateFormat("created_at", "%Y-%m"))

	// ILike — same as PG
	assert.Equal(t, "name ILIKE ?", d.ILike("name", "?"))

	// JSONMergePatch — same as PG
	assert.Equal(t, "COALESCE(extra_config::jsonb, '{}') || '{\"key\":\"val\"}'::jsonb",
		d.JSONMergePatch("extra_config", "'{\"key\":\"val\"}'"))
}

func TestKingbaseDialect_DSNURL(t *testing.T) {
	d := testKingbaseDialect()
	got := d.dsnURL()
	assert.Equal(t, "postgres://kingbase:test@localhost:54321/crosslink?sslmode=disable", got)
}

// Both runtime caps ride the runtime pool's URL only. Migrations and the
// advisory lock dial with the bare dsnURL (see TestPostgresDialect_RuntimeCapsInDSN).
func TestKingbaseDialect_RuntimeDSNURL(t *testing.T) {
	d := testKingbaseDialect()
	assert.NotContains(t, d.dsnURL(), "statement_timeout")

	d.pg.statementTimeout, d.pg.idleTxTimeout = 90*time.Second, 45*time.Second
	assert.Equal(t, "postgres://kingbase:test@localhost:54321/crosslink?sslmode=disable&statement_timeout=90000&idle_in_transaction_session_timeout=45000", d.runtimeDSNURL())
	assert.NotContains(t, d.dsnURL(), "statement_timeout")

	d.pg.statementTimeout, d.pg.idleTxTimeout = 0, 0
	assert.Equal(t, d.dsnURL(), d.runtimeDSNURL())
}

// On a real PostgreSQL-compatible server: the KingbaseES dialect opens its
// runtime pool through lib/pq, and the URL form of the caps must reach the
// session the way the keyword form does for PostgreSQL.
func TestKingbaseDialect_RuntimePoolOnRealServer(t *testing.T) {
	s := pgscratch.New(t)
	d := NewKingbaseDialect(DBConfig{
		Driver: "kingbasees", Host: s.Config.Host, Port: s.Config.Port,
		User: s.Config.User, Password: s.Config.Password, DBName: s.Name, SSLMode: s.Config.SSLMode,
	})
	d.pg.statementTimeout, d.pg.idleTxTimeout = time.Second, time.Second
	db, err := d.InitDB()
	require.NoError(t, err, "connect to scratch database %s", s.Name)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	assert.Equal(t, 60, sqlDB.Stats().MaxOpenConnections, "pool opens with the built-in shape")

	for setting, want := range map[string]string{"statement_timeout": "1s", "idle_in_transaction_session_timeout": "1s"} {
		var shown string
		require.NoError(t, db.Raw("SHOW "+setting).Scan(&shown).Error)
		assert.Equal(t, want, shown, setting)
	}

	err = db.Exec("SELECT pg_sleep(3)").Error
	require.ErrorContains(t, err, "statement timeout")
}

func TestKingbaseDialect_Interface(t *testing.T) {
	var _ Dialect = NewKingbaseDialect(DBConfig{})
}
