package dialect

import "fmt"

// New creates a Dialect implementation based on the driver specified in cfg.
// PostgreSQL and KingbaseES — which speaks the PostgreSQL protocol and runs
// the same migration chain — are the supported databases. The drivers earlier
// releases accepted are refused by name, so a deployment still naming one
// learns why it no longer starts.
func New(cfg DBConfig) (Dialect, error) {
	switch cfg.Driver {
	case "postgres":
		return NewPostgresDialect(cfg), nil
	case "kingbase", "kingbasees":
		return NewKingbaseDialect(cfg), nil
	case "mysql", "oceanbase", "sqlite":
		return nil, fmt.Errorf("database driver %q is no longer supported: CrossLink runs on PostgreSQL only (docs/adr/005-postgresql-only-database.md)", cfg.Driver)
	default:
		return nil, fmt.Errorf("unsupported database driver: %q (supported: postgres, kingbasees)", cfg.Driver)
	}
}

// NewUncapped is New for a maintenance tool whose statements may all run
// long — a partition conversion over a very large table: the pool it opens
// carries no statement cap, whatever CL_DB_STATEMENT_TIMEOUT says. Work that
// is long only in places keeps New and lifts the cap per statement with
// WithoutStatementTimeout.
func NewUncapped(cfg DBConfig) (Dialect, error) {
	d, err := New(cfg)
	if err != nil {
		return nil, err
	}
	switch d := d.(type) {
	case *PostgresDialect:
		d.statementTimeout = 0
	case *KingbaseDialect:
		d.pg.statementTimeout = 0
	}
	return d, nil
}
