package dialect

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	_ "github.com/lib/pq"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// PostgresDialect implements the Dialect interface for PostgreSQL.
type PostgresDialect struct {
	cfg DBConfig
	// The two caps the runtime pool's connections carry (see the constants
	// below); 0 leaves the server default (no cap) for each.
	statementTimeout time.Duration
	idleTxTimeout    time.Duration
}

// NewPostgresDialect creates a new PostgresDialect with the given config.
func NewPostgresDialect(cfg DBConfig) *PostgresDialect {
	return &PostgresDialect{
		cfg:              cfg,
		statementTimeout: runtimeTimeout(pgStatementTimeoutEnv, pgStatementTimeoutDefault),
		idleTxTimeout:    runtimeTimeout(pgIdleTxTimeoutEnv, pgIdleTxTimeoutDefault),
	}
}

// Name returns the dialect identifier.
func (p *PostgresDialect) Name() string {
	return "postgres"
}

// MigrationDir returns the path to PostgreSQL migration files.
func (p *PostgresDialect) MigrationDir() string {
	return "migrations/postgres"
}

// Capabilities returns PostgreSQL's feature support.
func (p *PostgresDialect) Capabilities() Capabilities {
	return Capabilities{
		PartialIndex:     true,
		ConcurrentWrites: 100,
		AdvisoryLock:     true,
	}
}

// PoolConfig returns the recommended connection pool settings for PostgreSQL.
// They are the 5000-user soak-validated shape, and they are the built-in
// default because most deployments (offline package, systemd, bare metal)
// never set the pool keys: idle == open, so a burst that ebbs does not close
// and reopen connections; long lifetimes, so the pool does not oscillate and
// churn PG connections and ephemeral ports under load. Multi-replica
// deployments: replicas x 60 must fit the server's max_connections (PG's
// default of 100 fits one replica).
func (p *PostgresDialect) PoolConfig() PoolConfig {
	return PoolConfig{
		MaxOpenConns:    60,
		MaxIdleConns:    60,
		ConnMaxLifetime: time.Hour,
		ConnMaxIdleTime: 30 * time.Minute,
	}
}

// PartitionSupport returns native partitioning support.
func (p *PostgresDialect) PartitionSupport() PartitionSupport {
	return PartitionNative
}

// InitDB opens a GORM connection to PostgreSQL with pool settings.
func (p *PostgresDialect) InitDB() (*gorm.DB, error) {
	db, err := gorm.Open(postgres.Open(p.dsn()), gormRuntimeConfig())
	if err != nil {
		// 28P01 (bad password) after a redeploy almost always means the
		// pgdata volume predates the current credentials: PostgreSQL applies
		// POSTGRES_PASSWORD only when initializing an EMPTY volume. Say so —
		// the bare SASL failure sends operators chasing the wrong cause.
		if strings.Contains(err.Error(), "28P01") || strings.Contains(err.Error(), "password authentication failed") {
			return nil, fmt.Errorf(`open database: %w
hint: postgres rejected these credentials. If the database volume was created by an
earlier install, it still authenticates with THAT install's password (POSTGRES_PASSWORD
only applies when initializing an empty volume). Either restore the original DB_PASSWORD,
or recreate the database volume (docker compose down -v -- WARNING: destroys all data)`, err)
		}
		return nil, fmt.Errorf("open database: %w", err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("get sql.DB: %w", err)
	}

	pool := applyPoolOverrides(p.PoolConfig(), p.cfg)
	sqlDB.SetMaxOpenConns(pool.MaxOpenConns)
	sqlDB.SetMaxIdleConns(pool.MaxIdleConns)
	sqlDB.SetConnMaxLifetime(pool.ConnMaxLifetime)
	sqlDB.SetConnMaxIdleTime(pool.ConnMaxIdleTime)
	// F-3: the effective pool config is part of the capacity evidence — log
	// it at boot so every run's ground truth is in its own gw.log (ladder
	// campaigns observed behavior consistent with the DIALECT defaults on
	// some launches and the env overrides on others; this line makes the
	// divergence diagnosable per-process instead of inferential).
	slog.Info("postgres pool armed",
		"max_open", pool.MaxOpenConns, "max_idle", pool.MaxIdleConns,
		"conn_max_lifetime", pool.ConnMaxLifetime.String(), "conn_max_idle_time", pool.ConnMaxIdleTime.String(),
		"statement_timeout", p.statementTimeout.String(), "idle_in_transaction_session_timeout", p.idleTxTimeout.String())

	return db, nil
}

// RunMigrations runs golang-migrate using files from MigrationDir.
func (p *PostgresDialect) RunMigrations(ctx context.Context) error {
	m, err := migrate.New(
		"file://"+p.MigrationDir(),
		p.dsnURL(),
	)
	if err != nil {
		return fmt.Errorf("create migrator: %w", err)
	}
	skip, err := skipForeignSchemaVersion(m, p.MigrationDir())
	if err != nil {
		return fmt.Errorf("inspect schema version: %w", err)
	}
	if !skip {
		if err := m.Up(); err != nil && err != migrate.ErrNoChange {
			return fmt.Errorf("run migrations: %w", err)
		}
		if err := assertSchemaVersionCurrent(m, p.MigrationDir()); err != nil {
			return err
		}
	}
	return nil
}

// AcquireMigrationLock takes a pg_advisory_lock on a separate connection
// to prevent concurrent migration execution in multi-instance deployments.
// The returned function releases the lock and closes the connection.
func (p *PostgresDialect) AcquireMigrationLock() (func(), error) {
	lockDB, err := sql.Open("postgres", p.dsnURL())
	if err != nil {
		return nil, fmt.Errorf("open migration lock connection: %w", err)
	}

	if _, err := lockDB.Exec("SELECT pg_advisory_lock(20260518)"); err != nil {
		lockDB.Close()
		return nil, fmt.Errorf("acquire migration lock: %w", err)
	}

	release := func() {
		lockDB.Exec("SELECT pg_advisory_unlock(20260518)")
		lockDB.Close()
	}
	return release, nil
}

// EnsureMonthlyPartitions creates monthly partitions for the given table,
// covering from the current month through months-1 months ahead, plus a default partition.
//
// A partition named for a month covers exactly that month, from the 1st to the
// next 1st — the bounds migration 000039 created the first twelve with. They
// are date literals, which the server reads in the connection's time zone, so
// a month starts at midnight on the 1st of the statistics zone — the zone the
// migrator's connections run in too, which is what keeps this in step with the
// first twelve.
//
// Run on any other day, this used to create the months ahead from that day's
// date (on the 19th, January's partition covered January 19 to February 19):
// the month's first days had no partition of their own and landed in the
// default one, where queries cannot prune by time — and the whole months it
// builds now overlapped those. Migration 000149 corrects the partitions built
// that way; this function leaves an existing partition as it is.
//
// The statistics zone is meant to be set at install time and left. Changing it
// afterwards moves the month boundaries of the partitions built from then on,
// not of the ones already there: the first new month overlaps the last old one
// and is refused, and its rows fall into the default partition.
func (p *PostgresDialect) EnsureMonthlyPartitions(ctx context.Context, db *gorm.DB, table string, months int) error {
	first := utcMonthStart(time.Now())
	for i := 0; i < months; i++ {
		from := first.AddDate(0, i, 0)
		to := from.AddDate(0, 1, 0)
		partName := fmt.Sprintf("%s_%d_%02d", table, from.Year(), from.Month())
		sql := fmt.Sprintf(
			"CREATE TABLE IF NOT EXISTS %s PARTITION OF %s FOR VALUES FROM ('%s') TO ('%s')",
			partName, table, from.Format("2006-01-02"), to.Format("2006-01-02"),
		)
		if err := db.WithContext(ctx).Exec(sql).Error; err != nil {
			if !strings.Contains(err.Error(), "already exists") {
				return fmt.Errorf("create partition %s: %w", partName, err)
			}
		}
	}
	// Ensure default partition exists
	defPart := fmt.Sprintf("%s_default", table)
	sql := fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s PARTITION OF %s DEFAULT", defPart, table)
	if err := db.WithContext(ctx).Exec(sql).Error; err != nil {
		if !strings.Contains(err.Error(), "already exists") {
			return fmt.Errorf("create default partition: %w", err)
		}
	}
	return nil
}

// utcMonthStart is the first instant of t's UTC month. Only its date is used:
// a partition is named by the month of that date and bounded by its literal.
func utcMonthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// DateTrunc returns a date_trunc expression for PostgreSQL.
func (p *PostgresDialect) DateTrunc(granularity string, column string) string {
	return fmt.Sprintf("date_trunc('%s', %s)", granularity, column)
}

// DateFormat returns a TO_CHAR expression for PostgreSQL, converting %Y/%m/%d to YYYY/MM/DD.
func (p *PostgresDialect) DateFormat(column string, format string) string {
	pgFormat := strings.ReplaceAll(format, "%Y", "YYYY")
	pgFormat = strings.ReplaceAll(pgFormat, "%m", "MM")
	pgFormat = strings.ReplaceAll(pgFormat, "%d", "DD")
	return fmt.Sprintf("TO_CHAR(%s, '%s')", column, pgFormat)
}

// ILike returns a case-insensitive LIKE expression for PostgreSQL.
func (p *PostgresDialect) ILike(column string, param string) string {
	return fmt.Sprintf("%s ILIKE %s", column, param)
}

// JSONMergePatch returns a JSON merge/patch expression for PostgreSQL using jsonb concatenation.
func (p *PostgresDialect) JSONMergePatch(column string, jsonExpr string) string {
	return fmt.Sprintf("COALESCE(%s::jsonb, '{}') || %s::jsonb", column, jsonExpr)
}

// ConditionalCount returns a FILTER (WHERE ...) expression for conditional counting.
func (p *PostgresDialect) ConditionalCount(column string, value string) string {
	return fmt.Sprintf("COUNT(*) FILTER (WHERE %s = %s)", column, value)
}

// ConditionalSum returns a SUM(1) FILTER (WHERE ...) expression for conditional summing.
func (p *PostgresDialect) ConditionalSum(condition string) string {
	return fmt.Sprintf("COALESCE(SUM(1) FILTER (WHERE %s), 0)", condition)
}

// ConditionalSumCol returns a SUM(COALESCE(column,0)) FILTER (WHERE ...) expression.
func (p *PostgresDialect) ConditionalSumCol(column string, condition string) string {
	return fmt.Sprintf("COALESCE(SUM(COALESCE(%s, 0)) FILTER (WHERE %s), 0)", column, condition)
}

// ConditionalCountWhere returns a COUNT(*) FILTER (WHERE ...) expression.
func (p *PostgresDialect) ConditionalCountWhere(condition string) string {
	return fmt.Sprintf("COUNT(*) FILTER (WHERE %s)", condition)
}

// CastFloat returns a PostgreSQL float cast expression.
func (p *PostgresDialect) CastFloat(expr string) string {
	return expr + "::float"
}

// Shutdown closes the underlying SQL database connection.
func (p *PostgresDialect) Shutdown(db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// dsn returns the PostgreSQL keyword=value connection string.
// pgApplicationName tags every gateway connection in pg_stat_activity and
// the connection logs (F-3: campaign forensics could not distinguish gateway
// conns from psql probes — application_name makes the source explicit per
// connection). Overridable for multi-instance deployments via CL_DB_APP_NAME.
var pgApplicationName = func() string {
	if v := os.Getenv("CL_DB_APP_NAME"); v != "" {
		return v
	}
	return "crosslink_gateway"
}()

// pgConnectTimeout bounds EVERY postgres dial (boot open, pool refill,
// migration, advisory lock). F-bb (r78/r78e): without it lib/pq waits
// indefinitely for the startup message of a silent accept-hold listener, so
// a blackhole DB at BOOT hung the gateway before it could report anything.
// With it the boot dial fails in bounded time and the process exits with a
// clear "open database" error (fail-fast restart loop) instead of hanging.
// Default 5s; override via CL_DB_CONNECT_TIMEOUT (seconds, integers only).
var pgConnectTimeout = func() string {
	if v := os.Getenv("CL_DB_CONNECT_TIMEOUT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 300 {
			return v
		}
	}
	return "5"
}()

// Two caps ride every connection of the RUNTIME pool (gateway, config
// tools, key rotation, Guard app). The request path shares that pool, so
// anything that holds a connection for good is everyone's problem.
//
//   - pgStatementTimeoutEnv, per statement: a statement stuck on a lock, or
//     a runaway analytics query, otherwise pins a connection for good. Five
//     minutes is well above what the request path itself waits for (its
//     lookups carry 2–30s deadlines). Work that is legitimately longer — the
//     hourly aggregation over the usage table, a retention delete — lifts
//     the cap where it runs (WithoutStatementTimeout), and a maintenance
//     tool opens uncapped (NewUncapped); anything else the cap cancels fails
//     visibly and its owner retries.
//   - pgIdleTxTimeoutEnv, per connection: how long it may sit inside an open
//     transaction without running a statement. Fifteen minutes clears the
//     one transaction that is legitimately idle for long — the budget
//     calibration's exported snapshot, held open for at most ten minutes
//     (absSnapshotMaxHold) while its snapshot is paged — and still reaps a
//     transaction some code path forgot to finish.
//
// Both are seconds, integers only; 0 turns one off. They ride dsn() only:
// migrations and the advisory lock dial with dsnURL(), where waiting for
// another replica's migration and building an index on a big table are
// legitimate. KingbaseES dials its runtime pool the same way (runtimeDSNURL).
const (
	pgStatementTimeoutEnv     = "CL_DB_STATEMENT_TIMEOUT"
	pgStatementTimeoutDefault = 5 * time.Minute
	pgIdleTxTimeoutEnv        = "CL_DB_IDLE_TRANSACTION_TIMEOUT"
	pgIdleTxTimeoutDefault    = 15 * time.Minute
)

// runtimeTimeout reads one of the two caps: empty keeps def, 0 turns the cap
// off, anything else must be whole seconds (at most a day). A value that is
// none of these is ignored with a warning, never guessed at.
func runtimeTimeout(name string, def time.Duration) time.Duration {
	d, ok := parseTimeout(os.Getenv(name), def)
	if !ok {
		slog.Warn(name+" ignored: whole seconds only, 0 to turn the cap off — using the default",
			"value", os.Getenv(name), "default", def.String())
		return def
	}
	return d
}

func parseTimeout(raw string, def time.Duration) (time.Duration, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > 86400 {
		return 0, false
	}
	return time.Duration(n) * time.Second, true
}

// timeoutParams renders the two caps as connection parameters, each
// prefixed with sep: " " for the keyword=value DSN, "&" for the URL form.
func (p *PostgresDialect) timeoutParams(sep string) string {
	s := ""
	if p.statementTimeout > 0 {
		s += fmt.Sprintf("%sstatement_timeout=%d", sep, p.statementTimeout.Milliseconds())
	}
	if p.idleTxTimeout > 0 {
		s += fmt.Sprintf("%sidle_in_transaction_session_timeout=%d", sep, p.idleTxTimeout.Milliseconds())
	}
	return s
}

func (p *PostgresDialect) dsn() string {
	s := fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s application_name=%s connect_timeout=%s",
		p.cfg.Host, p.cfg.Port, p.cfg.User, p.cfg.Password, p.cfg.DBName, p.cfg.SSLMode, pgApplicationName, pgConnectTimeout)
	if p.cfg.Timezone != "" {
		s += fmt.Sprintf(" timezone=%s", p.cfg.Timezone)
	}
	return s + p.timeoutParams(" ")
}

// dsnURL returns the postgres:// URL format for golang-migrate.
func (p *PostgresDialect) dsnURL() string {
	s := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=%s&application_name=%s&connect_timeout=%s",
		p.cfg.User, p.cfg.Password, p.cfg.Host, p.cfg.Port, p.cfg.DBName, p.cfg.SSLMode, pgApplicationName+"_migrate", pgConnectTimeout)
	if p.cfg.Timezone != "" {
		s += fmt.Sprintf("&timezone=%s", p.cfg.Timezone)
	}
	return s
}
