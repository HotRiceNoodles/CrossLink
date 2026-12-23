package dialect

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/pgscratch"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// On a real server under a 1s cap, on a pool of exactly ONE connection: the
// connection the helper lifts the cap on is the one that goes back to the
// pool, so a lift that outlived its transaction would show on the next use.
func TestWithoutStatementTimeout_OnRealServer(t *testing.T) {
	s := pgscratch.New(t)
	p := NewPostgresDialect(DBConfig{
		Driver: "postgres", Host: s.Config.Host, Port: s.Config.Port,
		User: s.Config.User, Password: s.Config.Password, DBName: s.Name, SSLMode: s.Config.SSLMode,
		MaxOpenConns: 1, MaxIdleConns: 1,
	})
	p.statementTimeout = time.Second
	db, err := p.InitDB()
	require.NoError(t, err, "connect to scratch database %s", s.Name)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	ctx := context.Background()

	require.ErrorContains(t, db.Exec("SELECT pg_sleep(2)").Error, "statement timeout",
		"outside the helper the cap holds")

	require.NoError(t, WithoutStatementTimeout(ctx, db, func(tx *gorm.DB) error {
		return tx.Exec("SELECT pg_sleep(2)").Error
	}), "inside the helper the same statement completes")

	require.ErrorContains(t, db.Exec("SELECT pg_sleep(2)").Error, "statement timeout",
		"the lift must end with its transaction")

	// fn's error is the transaction's error — rolled back, not swallowed.
	sentinel := errors.New("stop")
	err = WithoutStatementTimeout(ctx, db, func(tx *gorm.DB) error { return sentinel })
	require.ErrorIs(t, err, sentinel)
}

// A database without the cap gets the same transaction and no SET: the unit
// tests' SQLite keeps running the callers the way it did.
func TestWithoutStatementTimeout_OnDatabaseWithoutCap(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1) // one :memory: database, not one per connection
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.Exec("CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)").Error)

	insert := func(tx *gorm.DB) error {
		return tx.Exec("INSERT INTO t (v) VALUES ('kept'), ('rolled back')").Error
	}
	require.NoError(t, WithoutStatementTimeout(context.Background(), db, insert))

	sentinel := errors.New("stop")
	err = WithoutStatementTimeout(context.Background(), db, func(tx *gorm.DB) error {
		if err := insert(tx); err != nil {
			return err
		}
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)

	var kept int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM t").Scan(&kept).Error)
	assert.EqualValues(t, 2, kept, "the second transaction rolled back with its error")
}

func TestNewUncapped(t *testing.T) {
	t.Setenv(pgStatementTimeoutEnv, "") // the default cap is what the tool must NOT get
	for _, driver := range []string{"postgres", "kingbasees"} {
		d, err := NewUncapped(DBConfig{Driver: driver, Host: "db", Port: 5432, User: "u", Password: "p", DBName: "d", SSLMode: "disable"})
		require.NoError(t, err)
		switch d := d.(type) {
		case *PostgresDialect:
			assert.Zero(t, d.statementTimeout, driver)
			assert.NotContains(t, d.dsn(), " statement_timeout=", driver)
		case *KingbaseDialect:
			assert.Zero(t, d.pg.statementTimeout, driver)
			assert.NotContains(t, d.runtimeDSNURL(), "&statement_timeout=", driver)
		default:
			t.Fatalf("%s: unexpected dialect %T", driver, d)
		}
	}
	_, err := NewUncapped(DBConfig{Driver: "mysql"})
	require.Error(t, err, "the retired drivers are refused the way New refuses them")
}

// On a real server the pool NewUncapped opens really carries no cap.
func TestNewUncapped_OnRealServer(t *testing.T) {
	t.Setenv(pgStatementTimeoutEnv, "")
	s := pgscratch.New(t)
	d, err := NewUncapped(DBConfig{
		Driver: "postgres", Host: s.Config.Host, Port: s.Config.Port,
		User: s.Config.User, Password: s.Config.Password, DBName: s.Name, SSLMode: s.Config.SSLMode,
	})
	require.NoError(t, err)
	db, err := d.InitDB()
	require.NoError(t, err, "connect to scratch database %s", s.Name)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	var shown string
	require.NoError(t, db.Raw("SHOW statement_timeout").Scan(&shown).Error)
	assert.Equal(t, "0", shown)
}
