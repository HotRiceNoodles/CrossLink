package admin

import (
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// 2A regression: Playground usage logs must persist TeamID so team-level
// budgets, calibration, and team reports reconcile with AdminReportBudgetUsage
// (which already deducts Redis team budgets from the JWT team_id).
func TestPlaygroundLogUsage_PersistsTeamID(t *testing.T) {
	t.Parallel()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

	usageSvc := service.NewUsageService(repository.NewUsageLogRepo(db))
	h := &PlaygroundHandler{usageSvc: usageSvc}

	route := &router.RouteResult{
		ProviderModel: "gpt-4o",
		ProviderRow:   &model.Provider{ID: 1, Name: "openai"},
		InputPrice:    1.0,
		OutputPrice:   2.0,
	}
	req := &domain.OpenAIRequest{Model: "gpt-4o"}

	// Team-scoped caller (team_id = 42): persisted row must carry TeamID = 42.
	h.logUsage("sess-1", 7, 42, service.Attribution{UserID: 5}, req, 100, 50, 0, 0, &service.CacheCost{Cost: 0.2}, nil, route, "openai", 10, 0, 0, 0, false, "", false, "hi", nil, "")
	// Platform super-admin (team_id = 0): persisted row keeps TeamID NULL.
	h.logUsage("sess-2", 7, 0, service.Attribution{}, req, 100, 50, 0, 0, &service.CacheCost{Cost: 0.2}, nil, route, "openai", 10, 0, 0, 0, false, "", false, "hi", nil, "")

	var rows []model.UsageLog
	require.NoError(t, db.Order("id ASC").Find(&rows).Error)
	require.Len(t, rows, 2)

	require.NotNil(t, rows[0].TeamID, "team-scoped playground call must persist team_id")
	assert.Equal(t, int64(42), *rows[0].TeamID)
	require.NotNil(t, rows[0].OrgID)
	assert.Equal(t, int64(7), *rows[0].OrgID)

	assert.Nil(t, rows[1].TeamID, "unassigned team_id=0 must stay NULL")

	// The signed-in caller is the person behind a playground row; zero stays NULL.
	require.NotNil(t, rows[0].UserID, "a playground row is attributed to the signed-in caller")
	assert.Equal(t, int64(5), *rows[0].UserID)
	assert.Nil(t, rows[1].UserID)
	assert.Nil(t, rows[0].ProjectID, "a playground call carries no key, so no project")
}
