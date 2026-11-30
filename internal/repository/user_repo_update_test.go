package repository

// The user-management handler loads a user (GetByID preloads Role), assigns
// the new RoleID and calls Update. A plain Save copied the preloaded role's
// primary key back onto role_id before writing, so a role change never
// reached the database: the request answered 200 and the user kept the old
// role. The revocation on demotion (audits #11 / #15) depends on the
// demotion itself being persisted.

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

func TestUserRepo_Update_PersistsRoleChangeWithRolePreloaded(t *testing.T) {
	t.Parallel()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Role{}, &model.User{}))
	// An in-memory sqlite database exists per connection; keep one.
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	repo := NewUserRepo(db)
	ctx := context.Background()

	admin := model.Role{Name: model.RoleAdmin, DisplayName: "admin", IsSystem: true}
	member := model.Role{Name: model.RoleMember, DisplayName: "member", IsSystem: true}
	require.NoError(t, db.Create(&admin).Error)
	require.NoError(t, db.Create(&member).Error)
	byID := model.User{Username: "by-id", DisplayName: "by-id", PasswordHash: "x", RoleID: admin.ID, Status: 1}
	require.NoError(t, db.Create(&byID).Error)
	require.NoError(t, db.Create(&model.User{Username: "by-name", DisplayName: "by-name", PasswordHash: "x", RoleID: admin.ID, Status: 1}).Error)

	for _, tc := range []struct {
		name string
		load func(repo *UserRepo) (*model.User, error)
	}{
		{"GetByID", func(repo *UserRepo) (*model.User, error) { return repo.GetByID(ctx, byID.ID) }},
		{"GetByUsername", func(repo *UserRepo) (*model.User, error) { return repo.GetByUsername(ctx, "by-name") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, err := tc.load(repo)
			require.NoError(t, err)
			require.Equal(t, admin.ID, u.Role.ID, "the row is loaded with its role")

			u.RoleID = member.ID
			require.NoError(t, repo.Update(ctx, u))

			after, err := repo.GetByID(ctx, u.ID)
			require.NoError(t, err)
			assert.Equal(t, member.ID, after.RoleID, "the role change must reach the database")
			assert.Equal(t, model.RoleMember, after.Role.Name)

			// Save still writes every column of the user.
			loaded, err := repo.GetByID(ctx, u.ID)
			require.NoError(t, err)
			loaded.DisplayName = "renamed"
			loaded.TokenVersion = 3
			require.NoError(t, repo.Update(ctx, loaded))
			after, err = repo.GetByID(ctx, u.ID)
			require.NoError(t, err)
			assert.Equal(t, "renamed", after.DisplayName)
			assert.Equal(t, 3, after.TokenVersion)
		})
	}
}
