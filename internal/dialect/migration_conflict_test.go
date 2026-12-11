package dialect

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// migrationDirFor resolves the migrations root: the repo root relative to this
// package (…/migrations). Inside the commercial merged build tree the same
// layout holds — the overlay migrations have already been copied in by the
// build script, so the test below guards the MERGED chain there and the
// community chain in the community repo.
func migrationDirFor(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	require.NoError(t, err)
	root := filepath.Join(wd, "..", "..", "migrations")
	require.DirExists(t, root)
	return root
}

// TestMigrationVersionsUniquePerDialect asserts that within the migration
// chain, no version number appears twice with the same direction. This is the
// file-level equivalent of what golang-migrate's source enforces at load time
// — and the exact class that broke the merged chains before the overlay
// renumbering (audit item 6: CI must reject same-dialect same-direction
// duplicate versions).
func TestMigrationVersionsUniquePerDialect(t *testing.T) {
	t.Parallel()
	root := migrationDirFor(t)

	const dialect = "postgres"
	dir := filepath.Join(root, dialect)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	seen := map[string]string{} // "version.direction" → first file name
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".sql") {
			continue
		}
		version := strings.SplitN(name, "_", 2)[0]
		direction := "up"
		if strings.HasSuffix(name, ".down.sql") {
			direction = "down"
		}
		key := version + "." + direction
		if prev, dup := seen[key]; dup {
			t.Errorf("duplicate migration version %s in %s: %s and %s (audit item 6: renumber one of them)", key, dialect, prev, name)
			continue
		}
		seen[key] = name
	}
	require.NotEmpty(t, seen, "dialect %s has no migrations — layout changed?", dialect)
}
