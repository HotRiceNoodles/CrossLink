package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// 3A regression: admin views return dual cost metrics (upstream cost +
// customer-billable cost), whereas non-admin team callers only see the
// customer-billable basis across Stats, DailyTrend, ModelDistribution,
// TeamStats, and List — never leaking upstream procurement pricing or markup.
func TestUsageEndpoints_DualCostAndPerspectiveIsolation(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.Team{}, &model.UsageLog{}))

	teamID := int64(9)
	require.NoError(t, db.Create(&model.Team{ID: teamID, Name: "eng", DisplayName: "Eng", Status: 1}).Error)

	now := time.Now().UTC()
	// Markup 2× row: upstream=10, billable=20; legacy row: upstream=5, billable=0 (fallback 5).
	require.NoError(t, db.Create(&model.UsageLog{
		RequestID: "u1", TeamID: &teamID, ModelRequested: "gpt-4o", InputTokens: 1000, OutputTokens: 1000,
		Cost: 10, BillableCost: 20, StatusCode: 200, CreatedAt: now,
	}).Error)
	require.NoError(t, db.Create(&model.UsageLog{
		RequestID: "u2", TeamID: &teamID, ModelRequested: "gpt-4o", InputTokens: 500, OutputTokens: 500,
		Cost: 5, BillableCost: 0, StatusCode: 200, CreatedAt: now,
	}).Error)

	h := NewUsageHandler(db, "", nil)

	call := func(path string, role string, fn func(*gin.Context)) map[string]any {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, path, nil)
		c.Set("role_name", role)
		c.Set("team_id", teamID)
		fn(c)
		require.Equal(t, http.StatusOK, w.Code, "path=%s role=%s body=%s", path, role, w.Body.String())
		var out map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out
	}

	// 1. Stats: admin sees total_cost=15 (upstream) and total_billable_cost=25 (billable).
	adminStats := call("/usage/stats", "admin", h.Stats)["data"].(map[string]any)
	assert.Equal(t, "dual", adminStats["cost_basis"])
	assert.InDelta(t, 15.0, adminStats["total_cost"], 1e-9)
	assert.InDelta(t, 25.0, adminStats["total_billable_cost"], 1e-9)

	// Non-admin sees billable 25 on both total_cost and total_billable_cost.
	memberStats := call("/usage/stats", "member", h.Stats)["data"].(map[string]any)
	assert.Equal(t, "billable", memberStats["cost_basis"])
	assert.InDelta(t, 25.0, memberStats["total_cost"], 1e-9)
	assert.InDelta(t, 25.0, memberStats["total_billable_cost"], 1e-9)

	// 2. DailyTrend
	adminDaily := call("/usage/daily?days=7", "admin", h.DailyTrend)["data"].([]any)[0].(map[string]any)
	assert.InDelta(t, 15.0, adminDaily["cost"], 1e-9)
	assert.InDelta(t, 25.0, adminDaily["billable_cost"], 1e-9)

	memberDaily := call("/usage/daily?days=7", "member", h.DailyTrend)["data"].([]any)[0].(map[string]any)
	assert.InDelta(t, 25.0, memberDaily["cost"], 1e-9)
	assert.InDelta(t, 25.0, memberDaily["billable_cost"], 1e-9)

	// 3. ModelDistribution
	adminModel := call("/usage/models?days=7", "admin", h.ModelDistribution)["data"].([]any)[0].(map[string]any)
	assert.InDelta(t, 15.0, adminModel["cost"], 1e-9)
	assert.InDelta(t, 25.0, adminModel["billable_cost"], 1e-9)

	memberModel := call("/usage/models?days=7", "member", h.ModelDistribution)["data"].([]any)[0].(map[string]any)
	assert.InDelta(t, 25.0, memberModel["cost"], 1e-9)
	assert.InDelta(t, 25.0, memberModel["billable_cost"], 1e-9)

	// 4. TeamStats
	adminTeam := call("/usage/teams?days=7", "admin", h.TeamStats)["data"].([]any)[0].(map[string]any)
	assert.InDelta(t, 15.0, adminTeam["total_cost"], 1e-9)
	assert.InDelta(t, 25.0, adminTeam["total_billable_cost"], 1e-9)

	memberTeam := call("/usage/teams?days=7", "member", h.TeamStats)["data"].([]any)[0].(map[string]any)
	assert.InDelta(t, 25.0, memberTeam["total_cost"], 1e-9)
	assert.InDelta(t, 25.0, memberTeam["total_billable_cost"], 1e-9)

	// 5. List masks upstream cost for non-admin callers.
	memberList := call("/usage?page=1&page_size=10", "member", h.List)["data"].([]any)
	require.Len(t, memberList, 2)
	for _, raw := range memberList {
		row := raw.(map[string]any)
		assert.InDelta(t, row["billable_cost"], row["cost"], 1e-9, "non-admin list must mask upstream cost")
	}
}
