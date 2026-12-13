package dialect

import (
	"context"
	"time"

	"gorm.io/gorm"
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
	// TimeGteExpr / TimeLtExpr compare a TEXT-stored timestamp column
	// against a bound time argument. SQLite stores mixed text formats
	// ('T'- vs space-separated, 'Z' vs offset), so a raw text compare of a
	// single bound form flips at separator mismatches; the dialect wraps the
	// column in a normalizer. Typed-timestamp databases compare directly.
	TimeGteExpr(column string) string // column >= ?
	TimeLtExpr(column string) string  // column < ?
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
		SkipDefaultTransaction: true,
		PrepareStmt:            true,
	}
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
