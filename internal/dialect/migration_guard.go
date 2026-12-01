package dialect

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/golang-migrate/migrate/v4"
)

// skipForeignSchemaVersion reconciles a database whose recorded schema
// version is absent from this build's migration chain — e.g. a shared
// database previously migrated by an enterprise build whose overlay occupies
// a reserved version range (106–110) that this chain skips. golang-migrate's
// Up() aborts startup on such a version ("no migration found for version N").
//
// If the recorded version is BELOW this chain's maximum, the missing range
// lies behind us and this build's own newer migrations are still pending:
// rebase the recorded version down to the highest chain version below it
// (Force clears no schema — it only rewrites schema_migrations) and let the
// caller's Up() continue from there. The two chains are disjoint by
// construction, so applying this build's newer migrations over the foreign
// range is exactly what the merged enterprise build does.
//
// If the recorded version is ABOVE this chain's maximum, the database truly
// belongs to a higher edition: return skip=true so the caller starts without
// migrating (rewinding would make the owning build re-apply its migrations).
func skipForeignSchemaVersion(m *migrate.Migrate, migrationDir string) (bool, error) {
	version, dirty, err := m.Version()
	if err != nil || dirty {
		return false, nil // fresh, unreadable, or dirty state: let Up() report it
	}
	versions, err := sourceVersions(migrationDir)
	if err != nil {
		return false, err
	}
	if versions[version] {
		return false, nil
	}
	floor, max := chainBounds(versions, version)
	if version > max || floor == 0 {
		slog.Warn("database schema version is not in this build's migration chain; skipping migrations",
			"db_version", version,
			"migration_dir", migrationDir,
			"hint", "database was migrated by a higher edition build; only that build can migrate it further")
		return true, nil
	}
	slog.Warn("database schema version sits in a disjoint migration range; continuing this build's chain",
		"db_version", version,
		"resume_from", floor,
		"migration_dir", migrationDir)
	if err := m.Force(int(floor)); err != nil {
		return false, fmt.Errorf("rebase schema version to %d: %w", floor, err)
	}
	return false, nil
}

// chainBounds returns floor = the highest version in versions strictly below
// target (0 if none), and max = the overall maximum version.
func chainBounds(versions map[uint]bool, target uint) (floor uint, max uint) {
	for v := range versions {
		if v > max {
			max = v
		}
		if v < target && v > floor {
			floor = v
		}
	}
	return floor, max
}

// assertSchemaVersionCurrent fails fast when the recorded version lags the
// chain after a successful Up. Code compiled against the chain's tail expects
// the tail's schema; letting the server run on a stale schema turns into
// confusing per-request failures deep in middleware (e.g. 503 auth_degraded
// when a column is missing) instead of a clear startup error. Call only on
// the non-skipped migration path.
func assertSchemaVersionCurrent(m *migrate.Migrate, migrationDir string) error {
	version, dirty, err := m.Version()
	if err != nil {
		return fmt.Errorf("read schema version after migration: %w", err)
	}
	if dirty {
		return fmt.Errorf("schema version %d is dirty after migration", version)
	}
	versions, err := sourceVersions(migrationDir)
	if err != nil {
		return err
	}
	_, max := chainBounds(versions, 0)
	if version < max {
		return fmt.Errorf("schema version %d lags this build's migration chain (max %d) after migration — refusing to start on a stale schema", version, max)
	}
	return nil
}

// sourceVersions parses the *.up.sql filenames in migrationDir into the set
// of versions the chain provides. Files whose numeric prefix does not parse
// (README, etc.) are ignored.
func sourceVersions(migrationDir string) (map[uint]bool, error) {
	entries, err := os.ReadDir(migrationDir)
	if err != nil {
		return nil, fmt.Errorf("read migration dir: %w", err)
	}
	versions := make(map[uint]bool, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".up.sql") {
			continue
		}
		v, err := strconv.ParseUint(strings.SplitN(name, "_", 2)[0], 10, 32)
		if err != nil {
			continue
		}
		versions[uint(v)] = true
	}
	return versions, nil
}
