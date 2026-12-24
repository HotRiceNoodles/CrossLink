package dialect

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Verify migration 000147 soft-deletes only redundant active memberships in the
// default organization for users who already hold an active membership in at
// least one other active (non-deleted) organization, while preserving users
// whose only other org is deleted or who only belong to default, and keeping
// earlier deleted_at timestamps intact on re-run.
func TestPostgresPruneDefaultOrgMembersMigration(t *testing.T) {
	requirePGTestDSN(t)
	root := migrationDirFor(t)
	t.Chdir(filepath.Dir(root))

	admin, err := sql.Open("postgres", pgTestDSN())
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	_, err = admin.Exec("DROP SCHEMA public CASCADE; CREATE SCHEMA public")
	require.NoError(t, err)

	d := NewPostgresDialect(pgTestDBConfig())
	db, err := d.InitDB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Shutdown(db) })
	require.NoError(t, d.RunMigrations(t.Context()))

	// Seed organizations: default (id=1) already exists from 000047.
	var acmeID, ghostID int64
	require.NoError(t, db.Raw("INSERT INTO organizations (name, display_name, status) VALUES ('acme-prune', 'Acme', 1) RETURNING id").Scan(&acmeID).Error)
	require.NoError(t, db.Raw("INSERT INTO organizations (name, display_name, status, deleted_at) VALUES ('ghost-prune', 'Ghost', 1, NOW() AT TIME ZONE 'UTC') RETURNING id").Scan(&ghostID).Error)

	var roleID int64
	require.NoError(t, db.Raw("INSERT INTO roles (name, display_name) VALUES ('prune-test-role', 'Prune') RETURNING id").Scan(&roleID).Error)
	seedUser := func(name string) int64 {
		var id int64
		require.NoError(t, db.Raw("INSERT INTO users (username, display_name, password_hash, role_id, status) VALUES (?, ?, 'x', ?, 1) RETURNING id", name, name, roleID).Scan(&id).Error)
		return id
	}
	uBothActive := seedUser("prune-both-active")
	uOnlyDefault := seedUser("prune-only-default")
	uGhostOrg := seedUser("prune-ghost-org")
	uAlreadyRemoved := seedUser("prune-already-removed")

	// Memberships before re-running 000147.
	require.NoError(t, db.Exec("INSERT INTO organization_members (org_id, user_id, role, joined_at) VALUES (1, ?, 'member', NOW() AT TIME ZONE 'UTC')", uBothActive).Error)
	require.NoError(t, db.Exec("INSERT INTO organization_members (org_id, user_id, role, joined_at) VALUES (?, ?, 'admin', NOW() AT TIME ZONE 'UTC')", acmeID, uBothActive).Error)

	require.NoError(t, db.Exec("INSERT INTO organization_members (org_id, user_id, role, joined_at) VALUES (1, ?, 'member', NOW() AT TIME ZONE 'UTC')", uOnlyDefault).Error)

	require.NoError(t, db.Exec("INSERT INTO organization_members (org_id, user_id, role, joined_at) VALUES (1, ?, 'member', NOW() AT TIME ZONE 'UTC')", uGhostOrg).Error)
	require.NoError(t, db.Exec("INSERT INTO organization_members (org_id, user_id, role, joined_at) VALUES (?, ?, 'member', NOW() AT TIME ZONE 'UTC')", ghostID, uGhostOrg).Error)

	priorDeletedAt := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, db.Exec("INSERT INTO organization_members (org_id, user_id, role, joined_at, deleted_at) VALUES (1, ?, 'member', NOW() AT TIME ZONE 'UTC', ?)", uAlreadyRemoved, priorDeletedAt).Error)
	require.NoError(t, db.Exec("INSERT INTO organization_members (org_id, user_id, role, joined_at) VALUES (?, ?, 'member', NOW() AT TIME ZONE 'UTC')", acmeID, uAlreadyRemoved).Error)

	up, err := os.ReadFile(filepath.Join(root, "postgres", "000147_prune_default_org_members.up.sql"))
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(up)).Error)
	// Re-run to verify idempotency.
	require.NoError(t, db.Exec(string(up)).Error)

	type memberRow struct {
		DeletedAt *time.Time
	}
	queryDefault := func(userID int64) memberRow {
		var row memberRow
		require.NoError(t, db.Raw("SELECT deleted_at FROM organization_members WHERE org_id = 1 AND user_id = ?", userID).Scan(&row).Error)
		return row
	}

	assert.NotNil(t, queryDefault(uBothActive).DeletedAt, "user with active non-default org is soft-deleted from default")
	assert.Nil(t, queryDefault(uOnlyDefault).DeletedAt, "user only in default stays active")
	assert.Nil(t, queryDefault(uGhostOrg).DeletedAt, "user whose other org is soft-deleted stays active in default")

	already := queryDefault(uAlreadyRemoved)
	require.NotNil(t, already.DeletedAt)
	// deleted_at is a timestamp without a time zone: it keeps the clock time
	// it was written with, and the session's zone is attached when it is read
	// back. The clock time is what must not have changed.
	const clock = "2006-01-02 15:04:05"
	assert.Equal(t, priorDeletedAt.Format(clock), already.DeletedAt.Format(clock), "existing soft-delete timestamp is not overwritten")

	// Active membership in acme is untouched.
	var acmeActive int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM organization_members WHERE org_id = ? AND user_id = ? AND deleted_at IS NULL", acmeID, uBothActive).Scan(&acmeActive).Error)
	assert.EqualValues(t, 1, acmeActive)
}
