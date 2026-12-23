package dialect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// Dialect isolates database-specific behavior behind a unified interface.
// PostgreSQL and KingbaseES implement this interface to handle connection
// management, migrations, locking, and partitioning.
type Dialect interface {
	// Identity
	Name() string // "postgres" or "kingbase"

	// Migration
	MigrationDir() string                    // e.g. "migrations/postgres"
	RunMigrations(ctx context.Context) error // golang-migrate over MigrationDir
	AcquireMigrationLock() (func(), error)   // returns release function

	// Partitioning
	PartitionSupport() PartitionSupport
	EnsureMonthlyPartitions(ctx context.Context, db *gorm.DB, table string, months int) error

	// SQL helpers for cross-database query construction.
	DateTrunc(granularity string, column string) string       // "day"|"hour" → SQL expression
	DateFormat(column string, format string) string           // "%Y-%m" style → SQL expression
	ILike(column string, param string) string                 // case-insensitive LIKE
	JSONMergePatch(column string, jsonExpr string) string     // JSON merge/patch
	ConditionalCount(column string, value string) string      // COUNT(*) FILTER (WHERE col = value)
	ConditionalSum(condition string) string                   // SUM(1) FILTER (WHERE cond)
	ConditionalSumCol(column string, condition string) string // SUM(COALESCE(col,0)) FILTER (WHERE cond)
	ConditionalCountWhere(condition string) string            // COUNT(*) FILTER (WHERE cond)
	CastFloat(expr string) string                             // expr::float

	// Lifecycle
	Capabilities() Capabilities
	PoolConfig() PoolConfig
	InitDB() (*gorm.DB, error)  // opens the connection and applies the pool config
	Shutdown(db *gorm.DB) error // closes the connection
}

// Capabilities describes what the database engine supports.
type Capabilities struct {
	PartialIndex     bool // WHERE clause on an index
	ConcurrentWrites int  // Max concurrent writers
	AdvisoryLock     bool // Advisory lock for migration mutual exclusion
}

// PoolConfig holds connection pool settings.
type PoolConfig struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
}

// PartitionSupport indicates the database's partitioning capability.
type PartitionSupport int

const (
	PartitionNone   PartitionSupport = iota // plain tables + archival
	PartitionNative                         // PostgreSQL, KingbaseES — native RANGE partitioning
)

// DBConfig is the database-agnostic config passed to dialect implementations.
// It mirrors config.DatabaseConfig plus Driver, so the dialect layer doesn't
// depend on the config package.
type DBConfig struct {
	Driver   string
	Host     string
	Port     int
	User     string
	Password string
	DBName   string
	SSLMode  string
	Timezone string // e.g. "UTC" — appended to the DSN

	// Pool overrides; zero values keep the dialect's built-in defaults.
	// Multi-replica deployments set these so that
	// replicas x MaxOpenConns fits the server's max_connections.
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
}

// gormRuntimeConfig is the shared GORM runtime configuration for every
// dialect's InitDB:
//
//   - SkipDefaultTransaction: GORM's implicit BEGIN/COMMIT wrapper around
//     single writes buys nothing here (each write is one statement and stays
//     atomic on its own) and adds two round trips per write. Explicit
//     Transaction() calls are unaffected.
//   - PrepareStmt: the hot paths (usage-log insert, budget/rate-limit reads,
//     aggregator SQL) run a bounded set of fixed-shape statements; caching
//     their prepared statements removes a parse/plan round trip each.
//   - Logger: GORM's default, except that a "record not found" answer or a
//     write a unique index refuses is not an error line — see newGormLogger.
//
// PrepareStmt safety: migrations run through golang-migrate's own connection,
// not this handle, so they never populate or invalidate the statement cache.
// The only in-process DDL — the daily EnsureMonthlyPartitions renewal
// (app.go) — runs CREATE TABLE IF NOT EXISTS ... PARTITION OF / REORGANIZE
// PARTITION, which never changes a cached statement's result type (PG's
// "cached plan must not change result type" fires only on column changes).
// Shape cardinality is bounded: the variable-arity IN lists in the DataLens
// filter builder key the cache by arity, not per request.
func gormRuntimeConfig() *gorm.Config {
	return &gorm.Config{
		Logger:                 newGormLogger(os.Stdout),
		SkipDefaultTransaction: true,
		PrepareStmt:            true,
	}
}

// newGormLogger is GORM's default logger — failed statements and queries slower
// than 200ms go to the writer, nothing below warn — with two differences: a
// statement that answers "record not found" is not logged as an error, and
// neither is a write a unique index refuses.
//
// Lookups that are allowed to come back empty are routine here (the outbound
// allowlist that was never configured, a member without a team, the rotation
// watcher's key row) and each miss wrote an error line; on a walked two-replica
// instance all 359 database error lines were such misses. A slow miss is still
// reported as a slow query.
//
// A refused duplicate is how a 409 is made — the channel or user of a name
// that is taken, a member added twice — and the handler answers it without
// another word; on a walked instance four such answers were the only error
// lines left. A duplicate nobody asked for is still reported: by the handler
// that could not answer it, with what it was doing.
func newGormLogger(w io.Writer) gormlogger.Interface {
	return quietOnDuplicate{gormlogger.New(log.New(w, "\r\n", log.LstdFlags), gormlogger.Config{
		SlowThreshold:             200 * time.Millisecond,
		LogLevel:                  gormlogger.Warn,
		IgnoreRecordNotFoundError: true,
		Colorful:                  true,
	})}
}

// quietOnDuplicate traces everything as the logger under it does, except a
// statement refused by a unique index: that one is traced as if it had not
// failed, so a slow duplicate is still reported as a slow query.
type quietOnDuplicate struct {
	gormlogger.Interface
}

func (l quietOnDuplicate) LogMode(level gormlogger.LogLevel) gormlogger.Interface {
	return quietOnDuplicate{Interface: l.Interface.LogMode(level)}
}

func (l quietOnDuplicate) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	if isDuplicateKey(err) {
		err = nil
	}
	l.Interface.Trace(ctx, begin, fc, err)
}

// isDuplicateKey reports a write a unique index refused, recognised the way
// the handlers recognise it (admin.isDuplicateNameErr, which this package
// cannot import): PostgreSQL and KingbaseES end the message with
// "(SQLSTATE 23505)" in every locale, SQLite — the tests — says
// "UNIQUE constraint failed".
func isDuplicateKey(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "23505") || strings.Contains(msg, "UNIQUE constraint")
}

// applyPoolOverrides copies non-zero config pool settings over the dialect's
// recommended PoolConfig.
func applyPoolOverrides(pool PoolConfig, cfg DBConfig) PoolConfig {
	if cfg.MaxOpenConns > 0 {
		pool.MaxOpenConns = cfg.MaxOpenConns
	}
	if cfg.MaxIdleConns > 0 {
		pool.MaxIdleConns = cfg.MaxIdleConns
	}
	if cfg.ConnMaxLifetime > 0 {
		pool.ConnMaxLifetime = cfg.ConnMaxLifetime
	}
	if cfg.ConnMaxIdleTime > 0 {
		pool.ConnMaxIdleTime = cfg.ConnMaxIdleTime
	}
	return pool
}

// WithoutStatementTimeout runs fn on a transaction whose statements are not
// subject to the runtime cap (CL_DB_STATEMENT_TIMEOUT, see PostgresDialect).
// It is for work that is legitimately long and ran unbounded before the cap
// existed — the hourly aggregation over a large usage table, a retention
// delete — so that the cap protects the pool without changing that work.
// SET LOCAL lifts the cap for this transaction only: the connection goes
// back to the pool as it came. A database without the cap (the unit tests'
// SQLite) gets the same transaction and no SET.
func WithoutStatementTimeout(ctx context.Context, db *gorm.DB, fn func(tx *gorm.DB) error) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if tx.Name() == "postgres" {
			if err := tx.Exec("SET LOCAL statement_timeout = 0").Error; err != nil {
				return fmt.Errorf("lift statement timeout: %w", err)
			}
		}
		return fn(tx)
	})
}
