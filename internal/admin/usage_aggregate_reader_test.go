package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// 自定义角色只带汇总动作位时，与汇总查看者同一条线：经过汇总类接口的闸门（usage:stats）读整个组织——
// 坐在 eng 团队里，ops 团队的那条也在；成本按计费口径。没有组织（单租户部署没有组织）时仍是团队成员，
// 只读本团队：这条线是「有组织才读整个组织」。汇总与明细都有的角色照旧按团队。
func TestAggregateOnlyRole_ReadsTheWholeOrganizationOnAggregateRoutes(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.Team{}, &model.UsageLog{}, &model.Role{}, &model.RolePermission{}))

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
	role := func(name string, actions ...string) int64 {
		r := model.Role{Name: name, DisplayName: name}
		require.NoError(t, db.Create(&r).Error)
		for _, a := range actions {
			require.NoError(t, db.Create(&model.RolePermission{RoleID: r.ID, Action: a}).Error)
		}
		return r.ID
	}
	reporter := role("reporter", "usage:stats")
	reader := role("reader", "usage:stats", "usage:list")
	cache := middleware.NewPermissionCache(repository.NewRoleRepo(db))
	require.NoError(t, cache.Load())

	// 调用者的身份由认证中间件解析后放进上下文（这里直接放），后面接真实的闸门与处理程序。
	var who struct {
		roleID        int64
		orgID, teamID int64
	}
	identify := func(c *gin.Context) {
		c.Set("role_id", who.roleID)
		c.Set("role_name", "custom")
		c.Set("org_id", who.orgID)
		c.Set("team_id", who.teamID)
		c.Next()
	}
	h := NewUsageHandler(db, "", nil)
	gated := gin.New()
	gated.Use(identify)
	gated.GET("/stats", middleware.RequireAction(cache, "usage:stats"), h.Stats)
	gated.GET("/team-stats", middleware.RequireAction(cache, "usage:stats"), h.TeamStats)
	gated.GET("/list", middleware.RequireAction(cache, "usage:list"), h.List)
	through := func(roleID, orgID, teamID int64, path string) map[string]any {
		who.roleID, who.orgID, who.teamID = roleID, orgID, teamID
		w := httptest.NewRecorder()
		gated.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var out map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out["data"].(map[string]any)
	}
	requestsOf := func(data map[string]any) int64 {
		n, ok := data["total_requests"].(float64)
		require.True(t, ok, "total_requests: %v", data["total_requests"])
		return int64(n)
	}

	// 坐在 eng 团队里，读到整个组织 7 的两条——ops 的那条也在；成本按计费口径。
	stats := through(reporter, org7, teamEng, "/stats")
	assert.Equal(t, "billable", stats["cost_basis"])
	assert.EqualValues(t, 2, requestsOf(stats))
	assert.EqualValues(t, 25, stats["total_billable_cost"])

	// 不坐在任何团队里也一样：读的是组织，不是团队——原先这样的账号是一片空。
	assert.EqualValues(t, 2, requestsOf(through(reporter, org7, 0, "/stats")))

	// 没有组织（单租户部署）：仍是团队成员，只读本团队的那一条。
	assert.EqualValues(t, 1, requestsOf(through(reporter, 0, teamEng, "/stats")), "no organization to read across: the team's share")

	// 对照：同一个角色、同一批数据，不经过汇总类闸门读的是本团队——放大范围的是闸门记的那一笔。
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/admin/api/usage/stats", nil)
	c.Set("role_name", "custom")
	c.Set("org_id", org7)
	c.Set("team_id", teamEng)
	h.Stats(c)
	require.Equal(t, http.StatusOK, w.Code)
	var direct map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &direct))
	assert.EqualValues(t, 1, direct["data"].(map[string]any)["total_requests"], "without the gate the role is held to the team")

	// 汇总与明细都有的角色照旧按团队，明细也一样。
	assert.EqualValues(t, 1, requestsOf(through(reader, org7, teamEng, "/stats")))
	w = httptest.NewRecorder()
	gated.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/list", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var list map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
	assert.Len(t, list["data"].([]any), 1, "the rows stay the team's")
}

// usage_scope 与上面同一条线：平台管理员全部，组织管理员 / 汇总查看者 / 只读汇总的角色读本组织，
// 其余按团队，不在团队里为空。只读汇总的角色没有组织时按团队成员算；组织管理员与汇总查看者没有组织时为空。
func TestUsageScopeOf(t *testing.T) {
	t.Parallel()
	holds := func(actions ...string) func(string) bool {
		held := make(map[string]bool, len(actions))
		for _, a := range actions {
			held[a] = true
		}
		return func(a string) bool { return held[a] }
	}
	for _, tc := range []struct {
		name     string
		roleName string
		orgID    int64
		teamID   int64
		actions  []string
		want     string
	}{
		{"the platform admin", model.RoleAdmin, 0, 0, nil, UsageScopeAll},
		{"an org admin", model.RoleOrgAdmin, 7, 9, nil, UsageScopeOrg},
		{"the summary viewer", model.RoleSummaryViewer, 7, 0, []string{"usage:stats"}, UsageScopeOrg},
		{"a custom role with aggregates only", "reporter", 7, 9, []string{"usage:stats"}, UsageScopeOrg},
		{"the same, in no team", "reporter", 7, 0, []string{"usage:stats"}, UsageScopeOrg},
		{"the same with no organization: a team member", "reporter", 0, 9, []string{"usage:stats"}, UsageScopeTeam},
		{"the same with no organization and no team: nothing", "reporter", 0, 0, []string{"usage:stats"}, UsageScopeNone},
		{"a custom role with aggregates and rows", "reader", 7, 9, []string{"usage:stats", "usage:list"}, UsageScopeTeam},
		{"a team member", model.RoleMember, 7, 9, []string{"usage:list"}, UsageScopeTeam},
		{"a member of no team", model.RoleMember, 7, 0, []string{"usage:list"}, UsageScopeNone},
		{"an org admin with no organization reads nothing", model.RoleOrgAdmin, 0, 9, nil, UsageScopeNone},
	} {
		assert.Equal(t, tc.want, UsageScopeOf(tc.roleName, tc.orgID, tc.teamID, holds(tc.actions...)), tc.name)
	}
}

// /auth/permissions 把 usage_scope 带给控制台：按角色自己的动作位算（与闸门同一份数据），不按版本过滤后的清单。
func TestPermissions_ReportTheUsageScope(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Role{}, &model.RolePermission{}))
	adminRole := model.Role{Name: model.RoleAdmin, DisplayName: "Admin"}
	require.NoError(t, db.Create(&adminRole).Error)
	viewerRole := model.Role{Name: model.RoleSummaryViewer, DisplayName: "Summary viewer"}
	require.NoError(t, db.Create(&viewerRole).Error)
	require.NoError(t, db.Create(&model.RolePermission{RoleID: viewerRole.ID, Action: "usage:stats"}).Error)
	reporterRole := model.Role{Name: "reporter", DisplayName: "Reporter"}
	require.NoError(t, db.Create(&reporterRole).Error)
	require.NoError(t, db.Create(&model.RolePermission{RoleID: reporterRole.ID, Action: "usage:stats"}).Error)

	handler := GetPermissionsHandlerWith(repository.NewRoleRepo(db), nil, nil, nil)
	ask := func(role model.Role, orgID, teamID int64) string {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/admin/api/auth/permissions", nil)
		c.Set("role_id", role.ID)
		c.Set("role_name", role.Name)
		c.Set("org_id", orgID)
		c.Set("team_id", teamID)
		handler(c)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var out struct {
			Data map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		scope, _ := out.Data["usage_scope"].(string)
		return scope
	}
	assert.Equal(t, UsageScopeAll, ask(adminRole, 0, 0))
	assert.Equal(t, UsageScopeOrg, ask(viewerRole, 7, 9))
	assert.Equal(t, UsageScopeOrg, ask(reporterRole, 7, 9), "a custom role with aggregates only reads the whole org")
	assert.Equal(t, UsageScopeTeam, ask(reporterRole, 0, 9), "with no organization it is a team member")
}

// The login response carries the usage scope as well, the same field
// /auth/permissions reports: a session the console creates at login — not one
// it restores on a reload — has to know its scope from the first screen.
func TestLogin_ResponseCarriesTheUsageScope(t *testing.T) {
	t.Parallel()
	e := newRevocationEnv(t)
	require.NoError(t, e.db.AutoMigrate(&model.Team{}, &model.TeamMember{}, &model.Organization{}, &model.OrgMember{}, &model.RolePermission{}))
	reporterRole := model.Role{Name: "reporter", DisplayName: "Reporter"}
	require.NoError(t, e.db.Create(&reporterRole).Error)
	require.NoError(t, e.db.Create(&model.RolePermission{RoleID: reporterRole.ID, Action: "usage:stats"}).Error)
	reporter := &model.User{Username: "rep", PasswordHash: e.user.PasswordHash, DisplayName: "rep", RoleID: reporterRole.ID, Status: 1}
	require.NoError(t, e.db.Create(reporter).Error)
	team := &model.Team{Name: "scope-team", DisplayName: "范围组", OrgID: teamOrgID(33)}
	require.NoError(t, e.db.Create(team).Error)
	require.NoError(t, e.db.Create(&model.TeamMember{TeamID: team.ID, UserID: reporter.ID, Role: "member"}).Error)
	org := &model.Organization{Name: "scope-org", DisplayName: "范围组织", Status: 1}
	require.NoError(t, e.db.Create(org).Error)
	require.NoError(t, e.db.Create(&model.OrgMember{OrgID: org.ID, UserID: reporter.ID, Role: "member"}).Error)

	e.router.POST("/admin/api/auth/login", LoginHandler(
		repository.NewUserRepo(e.db), repository.NewTeamRepo(e.db), repository.NewRoleRepo(e.db),
		repository.NewOrgRepo(e.db), revocationTestCfg, nil, e.cp, nil, nil))

	scopeOf := func(username string) string {
		w := httptest.NewRecorder()
		body, err := json.Marshal(map[string]any{"username": username, "password": "old-pass-1234"})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/admin/api/auth/login", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		e.router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			Data struct {
				User map[string]any `json:"user"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		scope, _ := resp.Data.User["usage_scope"].(string)
		return scope
	}
	assert.Equal(t, UsageScopeOrg, scopeOf("rep"), "an aggregates-only role seated in a team reads the whole organization")
	assert.Equal(t, UsageScopeAll, scopeOf("alice"), "the platform admin reads every organization")
}
