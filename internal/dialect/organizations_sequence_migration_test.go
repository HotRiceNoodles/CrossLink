package dialect

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 在全新 PostgreSQL 上验证迁移 000117：000047 用显式 id 种下 default 组织，序列却停在 1，
// 修复前应用新建的第一个组织必然撞主键。需要显式提供 PG_TEST_DSN，并且会清空该库的 public。
func TestPostgresOrganizationSequenceCoversSeededRow(t *testing.T) {
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("需要显式提供 PG_TEST_DSN")
	}
	root := migrationDirFor(t)
	// The dialect resolves its migration directory relative to the working directory.
	t.Chdir(filepath.Dir(root))

	admin, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { admin.Close() })
	_, err = admin.Exec("DROP SCHEMA public CASCADE; CREATE SCHEMA public")
	require.NoError(t, err)

	d := NewPostgresDialect(pgTestDBConfig())
	db, err := d.InitDB()
	require.NoError(t, err)
	t.Cleanup(func() { d.Shutdown(db) })
	require.NoError(t, d.RunMigrations(t.Context()))

	var seeded int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM organizations WHERE id = 1 AND name = 'default'").Scan(&seeded).Error)
	assert.EqualValues(t, 1, seeded, "migration 000047 seeds the default organisation as id 1")

	// What CreateOrganisation does: insert without an id and let the sequence pick one.
	require.NoError(t, db.Exec("INSERT INTO organizations (name, display_name, status) VALUES ('sequence-probe', 'sequence probe', 1)").Error,
		"the first organisation created on a fresh database must not collide with the seeded row")
	t.Cleanup(func() { db.Exec("DELETE FROM organizations WHERE name = 'sequence-probe'") })
	var probeID int64
	require.NoError(t, db.Raw("SELECT id FROM organizations WHERE name = 'sequence-probe'").Scan(&probeID).Error)
	assert.Greater(t, probeID, int64(1))

	// Never backwards: a deployment whose sequence is already far ahead keeps it there.
	up, err := os.ReadFile(filepath.Join(root, "postgres", "000117_organizations_sequence_sync.up.sql"))
	require.NoError(t, err)
	require.NoError(t, db.Exec("SELECT setval('organizations_id_seq', 5000, true)").Error)
	require.NoError(t, db.Exec(string(up)).Error)
	var next int64
	require.NoError(t, db.Raw("SELECT nextval('organizations_id_seq')").Scan(&next).Error)
	assert.EqualValues(t, 5001, next, "the repair must not pull an advanced sequence back")
}
