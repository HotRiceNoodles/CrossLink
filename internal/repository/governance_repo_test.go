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

func TestCostCenterRepo_DeleteFreesNameAndKeepsRow(t *testing.T) {
	t.Parallel()
	db := governanceTestDB(t)
	ctx := context.Background()
	repo := NewCostCenterRepo(db)

	create := func(orgID int64, name string) error {
		return repo.Create(ctx, &model.CostCenter{OrgID: orgID, Name: name, Status: 1, CreatedByID: 1})
	}
	require.NoError(t, create(1, "财务"))
	require.Error(t, create(1, "财务"), "the same name twice in one organization")
	require.NoError(t, create(2, "财务"), "the same name in another organization")

	var first model.CostCenter
	require.NoError(t, db.Where("org_id = ?", 1).First(&first).Error)
	require.NoError(t, repo.Delete(ctx, first.ID))

	_, err := repo.GetByID(ctx, first.ID)
	require.ErrorIs(t, err, ErrCostCenterNotFound)

	// The soft-deleted row stays reachable: usage rows still point at it.
	kept, err := repo.ListByIDs(ctx, []int64{first.ID})
	require.NoError(t, err)
	require.Len(t, kept, 1)
	require.Equal(t, "财务", kept[0].Name)

	require.NoError(t, create(1, "财务"), "a deleted name frees up")

	all, err := repo.List(ctx, 1)
	require.NoError(t, err)
	require.Len(t, all, 1, "List returns undeleted rows of the organization only")
}

func TestCostCenterRepo_DeleteDetachingTeams(t *testing.T) {
	t.Parallel()
	db := governanceTestDB(t)
	ctx := context.Background()
	repo := NewCostCenterRepo(db)
	require.NoError(t, repo.Create(ctx, &model.CostCenter{OrgID: 1, Name: "财务", Status: 1, CreatedByID: 1}))
	var cc model.CostCenter
	require.NoError(t, db.First(&cc).Error)

	ccID := cc.ID
	other := int64(99)
	for _, team := range []*model.Team{
		{Name: "a", DisplayName: "a", CostCenterID: &ccID, CreatedByID: 1},
		{Name: "b", DisplayName: "b", CostCenterID: &ccID, CreatedByID: 1},
		{Name: "c", DisplayName: "c", CostCenterID: &other, CreatedByID: 1},
	} {
		require.NoError(t, db.Create(team).Error)
	}
	deleted := &model.Team{Name: "d", DisplayName: "d", CostCenterID: &ccID, CreatedByID: 1}
	require.NoError(t, db.Create(deleted).Error)
	require.NoError(t, db.Delete(deleted).Error)

	detached, err := repo.DeleteDetachingTeams(ctx, ccID)
	require.NoError(t, err)
	require.Equal(t, int64(2), detached)

	_, err = repo.GetByID(ctx, ccID)
	require.ErrorIs(t, err, ErrCostCenterNotFound, "the cost center is deleted in the same step")

	var stillAttached int64
	require.NoError(t, db.Model(&model.Team{}).Where("cost_center_id = ?", ccID).Count(&stillAttached).Error)
	require.Zero(t, stillAttached, "undeleted teams are detached")
	var untouched int64
	require.NoError(t, db.Model(&model.Team{}).Where("cost_center_id = ?", other).Count(&untouched).Error)
	require.Equal(t, int64(1), untouched, "teams of other cost centers are left alone")

	kept, err := repo.ListByIDs(ctx, []int64{ccID})
	require.NoError(t, err)
	require.Len(t, kept, 1, "the deleted row stays to name historical usage")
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

func TestApplicationRepo_ListByProjectAndOrganization(t *testing.T) {
	t.Parallel()
	db := governanceTestDB(t)
	ctx := context.Background()
	repo := NewApplicationRepo(db)

	for _, a := range []*model.Application{
		{OrgID: 1, ProjectID: 10, Name: "问答机器人", Status: 1, CreatedByID: 1},
		{OrgID: 1, ProjectID: 10, Name: "摘要", Status: 1, CreatedByID: 1},
		{OrgID: 2, ProjectID: 20, Name: "翻译", Status: 1, CreatedByID: 1},
	} {
		require.NoError(t, repo.Create(ctx, a))
	}
	require.Error(t, repo.Create(ctx, &model.Application{OrgID: 1, ProjectID: 10, Name: "问答机器人", Status: 1, CreatedByID: 1}),
		"the same name twice in one project")

	byProject, err := repo.List(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, byProject, 2)
	byOrg, err := repo.List(ctx, 2, 0)
	require.NoError(t, err)
	require.Len(t, byOrg, 1)
	require.Equal(t, "翻译", byOrg[0].Name)
}
