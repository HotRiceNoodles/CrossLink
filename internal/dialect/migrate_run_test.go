package dialect

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crosslink/internal/dialect/pgscratch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// migrationFiles is a directory laid out like the migration directory.
func migrationFiles(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, file := range []string{
		"000147_a.up.sql", "000147_a.down.sql", "000148_b.up.sql",
		"000149_c.up.sql", "000150_d.up.sql", "000151_e.sql", "README.md", "notes_000152.up.sql",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, file), nil, 0o644))
	}
	require.NoError(t, os.Mkdir(filepath.Join(dir, "000153_dir.up.sql"), 0o755))
	return dir
}

// The migrations between two versions, by their files: only *.up.sql, only
// inside the range, in order, without the suffix.
func TestAppliedMigrations(t *testing.T) {
	t.Parallel()
	dir := migrationFiles(t)

	assert.Equal(t, []string{"000147_a", "000148_b"}, appliedMigrations(dir, 0, 148), "from a fresh database")
	assert.Equal(t, []string{"000148_b", "000149_c", "000150_d"}, appliedMigrations(dir, 147, 150))
	assert.Equal(t, []string{"000147_a"}, appliedMigrations(dir, 0, 147), "the boundary version is included")
	assert.Empty(t, appliedMigrations(dir, 150, 150), "nothing between a version and itself")
	assert.Empty(t, appliedMigrations(filepath.Join(dir, "missing"), 0, 150), "a directory that cannot be read names nothing")
}

// captureLogs takes the process's log for the test. The default logger is
// swapped, so nothing else that logs may run alongside: not parallel.
func captureLogs(t *testing.T) func() string {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return func() string { return buf.String() }
}

// lines is what the log said so far, one entry per line that carries mark.
func lines(log, mark string) []string {
	var found []string
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, mark) {
			found = append(found, line)
		}
	}
	return found
}

// One line per start: which migrations were applied — from where, to where,
// named — or that there was nothing to do.
func TestLogMigration(t *testing.T) {
	logs := captureLogs(t)
	dir := migrationFiles(t)

	logMigration(dir, 147, 150)
	applied := logs()
	assert.Len(t, lines(applied, "database migrations applied"), 1)
	assert.Contains(t, applied, "from=147")
	assert.Contains(t, applied, "to=150")
	assert.Contains(t, applied, "count=3")
	assert.Contains(t, applied, "000148_b, 000149_c, 000150_d")

	logMigration(dir, 0, 148)
	fresh := logs()[len(applied):]
	assert.Contains(t, fresh, "from=none", "a database no migration had touched")
	assert.Contains(t, fresh, "000147_a, 000148_b")

	logMigration(dir, 150, 150)
	uptodate := logs()[len(applied)+len(fresh):]
	assert.Contains(t, uptodate, "database schema up to date")
	assert.Contains(t, uptodate, "version=150")
	assert.Empty(t, lines(uptodate, "migrations applied"))
}

// A start that applies migrations says which: the first start applies the
// whole chain and names its last migration, the next has nothing to do and
// says the schema is up to date. Before this line an upgrade left no trace in
// the gateway's log at all. Not parallel: pgscratch moves the working
// directory, and the log is the process's.
func TestRunMigrations_SaysWhatItApplied(t *testing.T) {
	t.Chdir(filepath.Join("..", ".."))
	s := pgscratch.New(t)
	p := NewPostgresDialect(DBConfig{
		Driver: "postgres", Host: s.Config.Host, Port: s.Config.Port,
		User: s.Config.User, Password: s.Config.Password, DBName: s.Name, SSLMode: s.Config.SSLMode,
	})
	logs := captureLogs(t)

	require.NoError(t, p.RunMigrations(context.Background()))
	first := logs()
	applied := lines(first, "database migrations applied")
	require.Len(t, applied, 1, first)
	assert.Contains(t, applied[0], "from=none")
	assert.Contains(t, applied[0], "000151_usage_logs_stream_end_and_estimate_markers", "the chain's last migration")
	assert.NotContains(t, first, "database schema up to date")

	require.NoError(t, p.RunMigrations(context.Background()))
	second := logs()
	assert.Len(t, lines(second, "database migrations applied"), 1, "nothing left to apply on the next start")
	assert.Contains(t, second, "database schema up to date")
	assert.Contains(t, second, "version=151")
}
