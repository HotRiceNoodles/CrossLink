package repository

// User management edits the status of the rows it lists. List hides disabled
// users, so once an admin disabled somebody that row was gone from the page:
// the "disabled" filter stayed empty and the user could not be re-enabled.
// ListAll is the opt-in view that keeps them.

import (
	"context"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestUserRepo_ListHidesDisabledUsers_ListAllKeepsThem(t *testing.T) {
	t.Parallel()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Role{}, &model.User{}, &model.Team{}, &model.TeamMember{}))
	// An in-memory sqlite database exists per connection; keep one.
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	repo := NewUserRepo(db)
	ctx := context.Background()

	role := model.Role{Name: model.RoleMember, DisplayName: "member", IsSystem: true}
	require.NoError(t, db.Create(&role).Error)
	active := model.User{Username: "active", DisplayName: "active", PasswordHash: "x", RoleID: role.ID}
	gone := model.User{Username: "gone", DisplayName: "gone", PasswordHash: "x", RoleID: role.ID}
	require.NoError(t, db.Create(&active).Error)
	require.NoError(t, db.Create(&gone).Error)
	// Create stores the column default for a zero Status, so disable explicitly.
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", gone.ID).Update("status", 0).Error)

	enabled, err := repo.List(ctx)
	require.NoError(t, err)
	require.Len(t, enabled, 1, "a disabled user is not offered to pickers")
	assert.Equal(t, "active", enabled[0].Username)

	all, err := repo.ListAll(ctx)
	require.NoError(t, err)
	require.Len(t, all, 2)
	// Same shape as List, role included. Order is not asserted: rows created
	// within one clock tick share created_at.
	assert.ElementsMatch(t, []string{"active", "gone"}, []string{all[0].Username, all[1].Username})
	for _, u := range all {
		assert.Equal(t, model.RoleMember, u.Role.Name, u.Username)
	}
}
