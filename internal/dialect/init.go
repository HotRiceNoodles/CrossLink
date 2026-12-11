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
