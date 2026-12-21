package repository

import (
	"context"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// A member's joined_at was the zero time — year 1 — in every row the running
// system wrote: GORM stamps CreatedAt by name and nothing else, the column's
// DEFAULT NOW() never applied, and the paths that add a member left the field
// alone. The model stamps it now, wherever the row is made.
func TestMember_JoinIsStampedWhereverTheRowIsMade(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.Organization{}, &model.OrgMember{}, &model.Team{}, &model.TeamMember{}))
	org := &model.Organization{Name: "org-a", DisplayName: "A", Status: 1}
	team := &model.Team{Name: "team-a", DisplayName: "A"}
	require.NoError(t, db.Create(org).Error)
	require.NoError(t, db.Create(team).Error)
	ctx := context.Background()

	before := time.Now().Add(-time.Second)
	// the two add-member paths
	require.NoError(t, NewOrgRepo(db).AddMember(ctx, &model.OrgMember{OrgID: org.ID, UserID: 7, Role: model.RoleMember}))
	require.NoError(t, NewTeamRepo(db).AddMember(ctx, &model.TeamMember{TeamID: team.ID, UserID: 7, Role: model.RoleMember}))
	// the start-up backfill: a row made of nothing but the pair
	require.NoError(t, db.FirstOrCreate(&model.OrgMember{}, model.OrgMember{OrgID: org.ID, UserID: 8}).Error)
	after := time.Now().Add(time.Second)

	joined := func(table string, user int64) time.Time {
		t.Helper()
		var at time.Time
		require.NoError(t, db.Table(table).Select("joined_at").Where("user_id = ?", user).Scan(&at).Error)
		return at
	}
	for _, row := range []struct {
		table string
		user  int64
	}{{"organization_members", 7}, {"team_members", 7}, {"organization_members", 8}} {
		at := joined(row.table, row.user)
		assert.False(t, at.Before(before), "%s user %d: joined at %s, before the row was made", row.table, row.user, at.Format(time.RFC3339))
		assert.False(t, at.After(after), "%s user %d: joined at %s, after the row was made", row.table, row.user, at.Format(time.RFC3339))
	}
}

// A removed member who is added again is a join again: the restored row is
// stamped anew, so one written before any stamp was made stops showing year 1.
func TestMember_RestoredRowIsStampedAnew(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.Organization{}, &model.OrgMember{}, &model.Team{}, &model.TeamMember{}))
	org := &model.Organization{Name: "org-a", DisplayName: "A", Status: 1}
	team := &model.Team{Name: "team-a", DisplayName: "A"}
	require.NoError(t, db.Create(org).Error)
	require.NoError(t, db.Create(team).Error)
	ctx := context.Background()

	/* two rows as an older version left them: removed, and stamped with the zero time (a map write is past the model's hook) */
	require.NoError(t, db.Table("organization_members").Create(map[string]any{"org_id": org.ID, "user_id": 7, "role": "member", "joined_at": time.Time{}, "deleted_at": time.Now()}).Error)
	require.NoError(t, db.Table("team_members").Create(map[string]any{"team_id": team.ID, "user_id": 7, "role": "member", "joined_at": time.Time{}, "deleted_at": time.Now()}).Error)

	before := time.Now().Add(-time.Second)
	require.NoError(t, NewOrgRepo(db).AddMember(ctx, &model.OrgMember{OrgID: org.ID, UserID: 7, Role: model.RoleAdmin}))
	require.NoError(t, NewTeamRepo(db).AddMember(ctx, &model.TeamMember{TeamID: team.ID, UserID: 7, Role: model.RoleAdmin}))
	after := time.Now().Add(time.Second)

	for name, read := range map[string]func() time.Time{
		"organization": func() time.Time {
			m, err := NewOrgRepo(db).GetMember(ctx, org.ID, 7)
			require.NoError(t, err)
			assert.Equal(t, model.RoleAdmin, m.Role)
			return m.JoinedAt
		},
		"team": func() time.Time {
			m, err := NewTeamRepo(db).GetMember(ctx, team.ID, 7)
			require.NoError(t, err)
			assert.Equal(t, model.RoleAdmin, m.Role)
			return m.JoinedAt
		},
	} {
		at := read()
		assert.False(t, at.Before(before), "%s: restored with the join at %s, not stamped anew", name, at.Format(time.RFC3339))
		assert.False(t, at.After(after), "%s: restored with the join at %s, not stamped anew", name, at.Format(time.RFC3339))
	}
}
