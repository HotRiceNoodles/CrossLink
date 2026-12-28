package repository

import (
	"context"
	"testing"

	"github.com/crosslink/internal/model"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func governanceTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.CostCenter{}, &model.Project{}, &model.Application{}, &model.Team{}))
	return db
}

func TestTeamRepo_DeleteDetachingProjects(t *testing.T) {
	t.Parallel()
	db := governanceTestDB(t)
	ctx := context.Background()
	repo := NewTeamRepo(db)
	require.NoError(t, repo.Create(ctx, &model.Team{Name: "mobile", DisplayName: "移动端", CreatedByID: 1}))
	var team model.Team
	require.NoError(t, db.First(&team).Error)

	other := int64(99)
	for _, project := range []*model.Project{
		{OrgID: 1, Name: "a", Status: 1, TeamID: &team.ID, CreatedByID: 1},
		{OrgID: 1, Name: "b", Status: 1, TeamID: &team.ID, CreatedByID: 1},
		{OrgID: 1, Name: "c", Status: 1, TeamID: &other, CreatedByID: 1},
	} {
		require.NoError(t, db.Create(project).Error)
	}
	deleted := &model.Project{OrgID: 1, Name: "d", Status: 1, TeamID: &team.ID, CreatedByID: 1}
	require.NoError(t, db.Create(deleted).Error)
	require.NoError(t, db.Delete(deleted).Error)

	detached, err := repo.DeleteDetachingProjects(ctx, team.ID)
	require.NoError(t, err)
	require.Equal(t, int64(2), detached)

	_, err = repo.GetByID(ctx, team.ID)
	require.ErrorIs(t, err, ErrTeamNotFound, "the team is deleted in the same step")

	var stillAttached int64
	require.NoError(t, db.Model(&model.Project{}).Where("team_id = ?", team.ID).Count(&stillAttached).Error)
	require.Zero(t, stillAttached, "undeleted projects are detached")
	var untouched int64
	require.NoError(t, db.Model(&model.Project{}).Where("team_id = ?", other).Count(&untouched).Error)
	require.Equal(t, int64(1), untouched, "projects of other teams are left alone")
}

func TestProjectRepo_ListScopesAndKeepsDeletedRows(t *testing.T) {
	t.Parallel()
	db := governanceTestDB(t)
	ctx := context.Background()
	repo := NewProjectRepo(db)

	for _, p := range []*model.Project{
		{OrgID: 1, Name: "门户", Status: 1, CreatedByID: 1},
		{OrgID: 1, Name: "客服", Status: 1, CreatedByID: 1},
		{OrgID: 2, Name: "报表", Status: 1, CreatedByID: 1},
		{OrgID: 2, Name: "门户", Status: 1, CreatedByID: 1},
	} {
		require.NoError(t, repo.Create(ctx, p))
	}
	require.Error(t, repo.Create(ctx, &model.Project{OrgID: 1, Name: "门户", Status: 1, CreatedByID: 1}),
		"the same name twice in one organization")
	var kefu model.Project
	require.NoError(t, db.Where("name = ?", "客服").First(&kefu).Error)
	require.NoError(t, repo.Delete(ctx, kefu.ID))

	scoped, err := repo.List(ctx, 1)
	require.NoError(t, err)
	require.Len(t, scoped, 1, "undeleted rows of one organization")
	all, err := repo.List(ctx, 0)
	require.NoError(t, err)
	require.Len(t, all, 3, "org 0 means no organization filter")

	kept, err := repo.ListByIDs(ctx, []int64{kefu.ID})
	require.NoError(t, err)
	require.Len(t, kept, 1)
	require.Equal(t, "客服", kept[0].Name)
}
