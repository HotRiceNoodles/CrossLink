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

// 汇总查看者（对外仅汇总）：读本组织的汇总，范围与组织管理员一致——整个组织，而不是
// 只有所在团队的那一份；成本按计费口径，上游成本只给平台管理员；没有组织的汇总查看者
// 读不到任何一行。即使有人给这个角色补上列表权限，它读到的也只是本组织的行。
func TestSummaryViewer_ReadsTheWholeOrganizationOnTheBillableBasis(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.Team{}, &model.UsageLog{}))

	teamEng, teamOps, org7, org8 := int64(9), int64(10), int64(7), int64(8)
	require.NoError(t, db.Create(&model.Team{ID: teamEng, Name: "eng", DisplayName: "Eng", Status: 1}).Error)
	require.NoError(t, db.Create(&model.Team{ID: teamOps, Name: "ops", DisplayName: "Ops", Status: 1}).Error)
	now := time.Now().UTC()
	for _, row := range []model.UsageLog{
		{RequestID: "u1", OrgID: &org7, TeamID: &teamEng, ModelRequested: "gpt-4o", Cost: 10, BillableCost: 20, StatusCode: 200, CreatedAt: now},
		{RequestID: "u2", OrgID: &org7, TeamID: &teamOps, ModelRequested: "gpt-4o", Cost: 5, BillableCost: 5, StatusCode: 200, CreatedAt: now},
		{RequestID: "u3", OrgID: &org8, ModelRequested: "gpt-4o", Cost: 100, BillableCost: 100, StatusCode: 200, CreatedAt: now},
	} {
		require.NoError(t, db.Create(&row).Error)
	}
	h := NewUsageHandler(db, "", nil)

	context := func(role string, orgID, teamID int64) (*gin.Context, *httptest.ResponseRecorder) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/admin/api/usage", nil)
		c.Set("role_name", role)
		c.Set("org_id", orgID)
		c.Set("team_id", teamID)
		return c, w
	}
	call := func(role string, orgID, teamID int64, fn func(*gin.Context)) map[string]any {
		c, w := context(role, orgID, teamID)
		fn(c)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var out map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out
	}

	// 坐在 eng 团队里，读到的是整个组织 7 的两条——ops 团队的那条也在。
	stats := call(model.RoleSummaryViewer, org7, teamEng, h.Stats)["data"].(map[string]any)
	assert.Equal(t, "billable", stats["cost_basis"], "the upstream basis is the platform admin's alone")
	assert.EqualValues(t, 2, stats["total_requests"])
	assert.EqualValues(t, 25, stats["total_cost"])
	assert.EqualValues(t, 25, stats["total_billable_cost"])
	assert.Len(t, call(model.RoleSummaryViewer, org7, teamEng, h.TeamStats)["data"].([]any), 2)

	// 列表的范围：只有本组织的行（列表权限本身不在这个角色的默认授权里）。
	list := call(model.RoleSummaryViewer, org7, teamEng, h.List)["data"].([]any)
	require.Len(t, list, 2)
	for _, raw := range list {
		row := raw.(map[string]any)
		assert.EqualValues(t, org7, row["org_id"])
		assert.InDelta(t, row["billable_cost"], row["cost"], 1e-9, "the row's upstream cost is masked")
	}

	// 没有组织：没有可读的范围，一行都不给。
	stats = call(model.RoleSummaryViewer, 0, teamEng, h.Stats)["data"].(map[string]any)
	assert.EqualValues(t, 0, stats["total_requests"])

	// 范围判定：和组织管理员同一口径。
	c, _ := context(model.RoleSummaryViewer, org7, teamEng)
	assert.True(t, IsSummaryViewer(c))
	assert.True(t, SeesWholeOrg(c))
	assert.True(t, ReadsWholeOrg(c))
	c, _ = context(model.RoleSummaryViewer, 0, teamEng)
	assert.False(t, ReadsWholeOrg(c), "no organization to read across")
	c, _ = context(model.RoleOrgAdmin, org7, teamEng)
	assert.False(t, IsSummaryViewer(c))
	assert.True(t, SeesWholeOrg(c) && ReadsWholeOrg(c), "the org admin's scope is unchanged")
	c, _ = context(model.RoleMember, org7, teamEng)
	assert.False(t, SeesWholeOrg(c) || ReadsWholeOrg(c), "a team member is still held to the team")
}

// 汇总查看者不是组织管理员：组织管理员的专属判定（组织范围守卫、团队可见范围）不认它。
func TestSummaryViewer_IsNotAnOrgAdmin(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/admin/api/teams", nil)
	c.Set("role_name", model.RoleSummaryViewer)
	assert.False(t, IsOrgAdmin(c))
	assert.False(t, IsAdmin(c))
}
