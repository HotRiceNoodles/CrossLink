package dialecttest

import (
	"time"
	"context"
	"fmt"

	"github.com/crosslink/internal/dialect"
	"gorm.io/gorm"
)

type sqliteDialect struct{}

var _ dialect.Dialect = sqliteDialect{}

// SQLite returns the dialect that shapes SQL for an in-memory SQLite database.
// Nothing here connects to or migrates a database: a test that boots product
// code needs PG instead.
func SQLite() dialect.Dialect { return sqliteDialect{} }

func (sqliteDialect) Name() string { return "sqlite" }

func (sqliteDialect) PartitionSupport() dialect.PartitionSupport { return dialect.PartitionNone }

func (sqliteDialect) Capabilities() dialect.Capabilities {
	return dialect.Capabilities{
		PartialIndex:     true,  // SQLite 3.9.0+
		ConcurrentWrites: 1,     // Single writer
		AdvisoryLock:     false, // Uses file lock instead
	}
}

func (sqliteDialect) PoolConfig() dialect.PoolConfig {
	return dialect.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1}
}

func (sqliteDialect) MigrationDir() string { panic(notSupported("MigrationDir")) }

func (sqliteDialect) RunMigrations(context.Context) error { panic(notSupported("RunMigrations")) }

func (sqliteDialect) AcquireMigrationLock() (func(), error) {
	panic(notSupported("AcquireMigrationLock"))
}

func (sqliteDialect) EnsureMonthlyPartitions(context.Context, *gorm.DB, string, int) error {
	panic(notSupported("EnsureMonthlyPartitions"))
}

func (sqliteDialect) InitDB() (*gorm.DB, error) { panic(notSupported("InitDB")) }

func (sqliteDialect) Shutdown(*gorm.DB) error { panic(notSupported("Shutdown")) }

func notSupported(method string) error {
	return fmt.Errorf("dialecttest.SQLite().%s: the product does not run on SQLite, use dialecttest.PG", method)
}

// DateTrunc returns a date truncation expression for SQLite.
func (sqliteDialect) DateTrunc(granularity string, column string) string {
	switch granularity {
	case "hour":
		return fmt.Sprintf("strftime('%%Y-%%m-%%d %%H:00:00', %s)", column)
	default: // "day" and others
		return fmt.Sprintf("DATE(%s)", column)
	}
}

// DateFormat returns a strftime expression for SQLite.
// TimeGteExpr / TimeLtExpr wrap the column in datetime(): SQLite stores
// TEXT timestamps in mixed forms ('T'- vs space-separated, 'Z' vs numeric
// offset), and the text compare of a single bound form flips at separator
// mismatches ('T' > ' ' breaks the < bound). datetime() normalizes any
// parseable instant to one UTC text form on both sides of the compare; the
// argument must be bound as the same normalized form (BoundTimeText).
func (sqliteDialect) TimeGteExpr(column string) string {
	return "strftime('%Y-%m-%d %H:%M:%S', " + column + ") >= ?"
}
func (sqliteDialect) TimeLtExpr(column string) string {
	return "strftime('%Y-%m-%d %H:%M:%S', " + column + ") < ?"
}

// BoundTimeText renders a time argument in datetime()'s output form.
func BoundTimeText(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.999999999")
}

func (sqliteDialect) DateFormat(column string, format string) string {
	return fmt.Sprintf("strftime('%s', %s)", format, column)
}

// ILike returns a LIKE expression for SQLite (case-insensitive by default for ASCII).
func (sqliteDialect) ILike(column string, param string) string {
	return fmt.Sprintf("%s LIKE %s", column, param)
}

// JSONMergePatch returns a json_patch expression for SQLite.
func (sqliteDialect) JSONMergePatch(column string, jsonExpr string) string {
	return fmt.Sprintf("json_patch(COALESCE(%s, '{}'), %s)", column, jsonExpr)
}

// ConditionalCount returns a SUM(CASE WHEN ...) expression for conditional counting.
func (sqliteDialect) ConditionalCount(column string, value string) string {
	return fmt.Sprintf("SUM(CASE WHEN %s = %s THEN 1 ELSE 0 END)", column, value)
}

// ConditionalSum returns a SUM(CASE WHEN ...) expression for conditional summing.
func (sqliteDialect) ConditionalSum(condition string) string {
	return fmt.Sprintf("SUM(CASE WHEN %s THEN 1 ELSE 0 END)", condition)
}

// ConditionalSumCol returns a SUM(CASE WHEN ... COALESCE(col,0)) expression.
func (sqliteDialect) ConditionalSumCol(column string, condition string) string {
	return fmt.Sprintf("COALESCE(SUM(CASE WHEN %s THEN COALESCE(%s, 0) ELSE 0 END), 0)", condition, column)
}

// ConditionalCountWhere returns a SUM(CASE WHEN cond THEN 1 ELSE 0 END) expression.
func (sqliteDialect) ConditionalCountWhere(condition string) string {
	return fmt.Sprintf("COALESCE(SUM(CASE WHEN %s THEN 1 ELSE 0 END), 0)", condition)
}

// CastFloat returns a SQLite float cast expression.
func (sqliteDialect) CastFloat(expr string) string {
	return "CAST(" + expr + " AS DOUBLE)"
}
