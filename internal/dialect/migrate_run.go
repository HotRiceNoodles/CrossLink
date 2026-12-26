package dialect

import (
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/golang-migrate/migrate/v4"
)

// bringSchemaUp runs the chain's pending migrations and says what it did. The
// migrator itself is silent, and nothing else reports an applied migration:
// an upgrade showed in the log only through what it broke or what the
// database happened to warn about, and to learn the schema version one had to
// query schema_migrations. So the log names the version the database was at,
// the version it is at now and every migration applied in between — and a
// start that had nothing to do says so.
func bringSchemaUp(m *migrate.Migrate, migrationDir string) error {
	before := recordedVersion(m)
	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		return fmt.Errorf("run migrations: %w", err)
	}
	after, dirty, err := m.Version()
	if err != nil {
		return fmt.Errorf("read schema version after migration: %w", err)
	}
	if !dirty {
		logMigration(migrationDir, before, after)
	}
	return assertSchemaVersionCurrent(m, migrationDir)
}

// recordedVersion is the schema version the database records; 0 when it
// records none — a database no migration has touched yet. A version that
// cannot be read is left for Up to report.
func recordedVersion(m *migrate.Migrate) uint {
	version, _, err := m.Version()
	if err != nil {
		return 0
	}
	return version
}

// logMigration is the one line per start that says where the schema stands.
func logMigration(migrationDir string, from, to uint) {
	if to == from {
		slog.Info("database schema up to date", "version", to)
		return
	}
	var fromLabel any = from
	if from == 0 {
		fromLabel = "none"
	}
	names := appliedMigrations(migrationDir, from, to)
	slog.Info("database migrations applied", "from", fromLabel, "to", to, "count", len(names), "migrations", strings.Join(names, ", "))
}

// appliedMigrations names, in order, the migrations with versions from
// (exclusive) to to (inclusive) — the files NNNNNN_name.up.sql without their
// suffix. A directory that cannot be read yields no names: the version
// numbers are still logged, and the schema check that follows reads the same
// directory and reports the problem.
func appliedMigrations(migrationDir string, from, to uint) []string {
	entries, err := os.ReadDir(migrationDir)
	if err != nil {
		return nil
	}
	type name struct {
		version uint
		name    string
	}
	var names []name
	for _, entry := range entries {
		file := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(file, ".up.sql") {
			continue
		}
		prefix, label, found := strings.Cut(strings.TrimSuffix(file, ".up.sql"), "_")
		if !found {
			continue
		}
		v, err := strconv.ParseUint(prefix, 10, 32)
		if err != nil || v <= uint64(from) || v > uint64(to) {
			continue
		}
		names = append(names, name{version: uint(v), name: prefix + "_" + label})
	}
	sort.Slice(names, func(i, j int) bool { return names[i].version < names[j].version })
	labels := make([]string, len(names))
	for i, n := range names {
		labels[i] = n.name
	}
	return labels
}
