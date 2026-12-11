package dialect

import (
	"path/filepath"
	"runtime"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// pgChain is a scratch PostgreSQL database with a golang-migrate handle on
// migrations/postgres: the executor a deployment uses, so a test replays the
// chain the way production applies it, down migrations included.
type pgChain struct {
	db *gorm.DB
	m  *migrate.Migrate
}

// pgChainAt leaves a scratch database migrated up to and including version.
// The chain is read relative to the working directory, so the process moves to
// the repository root: the calling test must not be parallel.
func pgChainAt(t *testing.T, version uint) *pgChain {
	t.Helper()
	dia, db := scratchPG(t)
	t.Chdir(filepath.Join("..", ".."))
	m, err := migrate.New("file://"+dia.MigrationDir(), dia.dsnURL())
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Migrate(version), "migrate to %d", version)
	return &pgChain{db: db, m: m}
}

// steps moves the chain n versions forward (n > 0) or back (n < 0).
func (c *pgChain) steps(t *testing.T, n int) {
	t.Helper()
	require.NoError(t, c.m.Steps(n), "migrate %d step(s)", n)
}

// to migrates to version, which may be the one the chain is already at.
func (c *pgChain) to(t *testing.T, version uint) {
	t.Helper()
	if err := c.m.Migrate(version); err != nil && err != migrate.ErrNoChange {
		require.NoError(t, err, "migrate to %d", version)
	}
}

// forgetApplied rewinds the recorded version to version without running
// anything — a database that lost its marker replays the migrations after it.
func (c *pgChain) forgetApplied(t *testing.T, version uint) {
	t.Helper()
	require.NoError(t, c.m.Force(int(version)), "force version %d", version)
}

// chainDir is migrations/postgres, resolved from this file's location: it
// holds whatever the working directory is, which the tests that replay the
// chain move.
var chainDir = func() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "migrations", "postgres")
}()

// chainTail is the highest version in migrations/postgres.
func chainTail(t *testing.T) uint {
	t.Helper()
	versions, err := sourceVersions(chainDir)
	require.NoError(t, err)
	_, max := chainBounds(versions, 0)
	require.NotZero(t, max, "migrations/postgres has no migrations")
	return max
}
