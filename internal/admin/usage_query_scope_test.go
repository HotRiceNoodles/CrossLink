package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// doGetScoped serves path as a platform admin (orgID 0) or as a tenant admin
// (orgID > 0) and returns the raw recorder: callers assert the status themselves.
func doGetScoped(path string, orgID int64, fn func(c *gin.Context)) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, path, nil)
	setAdminContext(c, 1, 1, "admin")
	if orgID != 0 {
		c.Set("org_id", orgID)
	}
	fn(c)
	return w
}

// templateStatsDB seeds two orgs, one template each, and usage that used them:
//
//	org 3  tpl-a  2 requests (one now, one an hour ago)
//	org 4  tpl-b  1 request
//	org 3  no template  1 request (never counted)
func templateStatsDB(t *testing.T) (*gorm.DB, *UsageHandler) {
	t.Helper()
	db := setupUsagePricingDB(t)
	require.NoError(t, db.AutoMigrate(&model.PromptTemplate{}))
	org3, org4, tplA, tplB := int64(3), int64(4), int64(11), int64(12)
	require.NoError(t, db.Create(&model.PromptTemplate{ID: tplA, Name: "tpl-a", OrgID: &org3, Status: 1}).Error)
	require.NoError(t, db.Create(&model.PromptTemplate{ID: tplB, Name: "tpl-b", OrgID: &org4, Status: 1}).Error)
	now := time.Now()
	row := func(org, tpl *int64, at time.Time) model.UsageLog {
		return model.UsageLog{RouteType: "api", ModelRequested: "m", ModelUsed: "m", InputTokens: 100, OutputTokens: 10,
			Cost: 0.1, BillableCost: 0.1, Currency: "CNY", StatusCode: 200, OrgID: org, TemplateID: tpl, CreatedAt: at}
	}
	rows := []model.UsageLog{
		row(&org3, &tplA, now),
		row(&org3, &tplA, now.Add(-time.Hour)),
		row(&org4, &tplB, now),
		row(&org3, nil, now),
	}
	require.NoError(t, db.Create(&rows).Error)
	return db, NewUsageHandler(db, "", nil)
}

type templateStatRow struct {
	TemplateID    int64   `json:"template_id"`
	TemplateName  string  `json:"template_name"`
	TotalRequests int64   `json:"total_requests"`
	TotalTokens   int64   `json:"total_tokens"`
	TotalCost     float64 `json:"total_cost"`
}

func decodeTemplateStats(t *testing.T, w *httptest.ResponseRecorder) []templateStatRow {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	var resp struct {
		Data []templateStatRow `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	return resp.Data
}

// prompt_templates shares created_at and org_id with usage_logs. On the old joined
// query a tenant scope (org_id) or a date filter (created_at) was "ambiguous column
// name" in every dialect, and the unchecked Scan served that as "no template usage".
func TestUsageTemplateStats_TenantScopeAndDateFilters(t *testing.T) {
	t.Parallel()
	_, h := templateStatsDB(t)
	today := time.Now().Format("2006-01-02")
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")

	t.Run("tenant scope alone", func(t *testing.T) {
		got := decodeTemplateStats(t, doGetScoped("/admin/api/usage/templates", 3, h.TemplateStats))
		require.Len(t, got, 1, "org 3 used one template")
		assert.Equal(t, int64(11), got[0].TemplateID)
		assert.Equal(t, "tpl-a", got[0].TemplateName)
		assert.Equal(t, int64(2), got[0].TotalRequests, "the template-less request is not counted")
		assert.Equal(t, int64(220), got[0].TotalTokens)
		assert.InDelta(t, 0.2, got[0].TotalCost, 1e-9)
	})

	t.Run("tenant scope with date filters", func(t *testing.T) {
		got := decodeTemplateStats(t, doGetScoped("/admin/api/usage/templates?start_date="+yesterday+"&end_date="+today, 3, h.TemplateStats))
		require.Len(t, got, 1)
		assert.Equal(t, int64(11), got[0].TemplateID)
	})

	t.Run("platform scope with date filters", func(t *testing.T) {
		got := decodeTemplateStats(t, doGetScoped("/admin/api/usage/templates?start_date="+yesterday+"&end_date="+today, 0, h.TemplateStats))
		require.Len(t, got, 2, "both orgs' templates")
		assert.Equal(t, int64(11), got[0].TemplateID, "most requests first")
		assert.Equal(t, int64(12), got[1].TemplateID)
	})

	t.Run("date filter that excludes every row", func(t *testing.T) {
		got := decodeTemplateStats(t, doGetScoped("/admin/api/usage/templates?start_date=2020-01-01&end_date=2020-01-02", 0, h.TemplateStats))
		assert.Empty(t, got)
	})
}

// Who reads a whole organization instead of one team: the platform admin and
// the org admin, by the role's name and whatever team either is in.
func TestSeesWholeOrg(t *testing.T) {
	t.Parallel()
	c, _ := newTestContext(t, http.MethodGet, "/", nil)
	for _, tc := range []struct {
		role  string
		whole bool
	}{
		{model.RoleAdmin, true},
		{model.RoleOrgAdmin, true},
		{model.RoleMember, false},
		{model.RoleViewer, false},
		{"", false},
	} {
		setAdminContext(c, 1, 1, tc.role)
		assert.Equal(t, tc.whole, SeesWholeOrg(c), "role %q", tc.role)
	}
}

// The usage list and the single-row read follow the same rule as the
// aggregates: an org admin reads the whole organization and no further, a team
// member their team, and a member outside every team nothing. A row the caller
// could not list is not found, not forbidden.
func TestUsageListAndGet_ScopeFollowsTheRole(t *testing.T) {
	t.Parallel()
	db := setupUsagePricingDB(t)
	org, other, teamA, teamB, teamC := int64(1), int64(2), int64(10), int64(20), int64(30)
	row := func(id string, org int64, team *int64) model.UsageLog {
		return model.UsageLog{RequestID: id, ModelRequested: "m", ModelUsed: "m", RouteType: "openai", StatusCode: 200,
			Cost: 1, BillableCost: 2, Currency: "CNY", OrgID: &org, TeamID: team, CreatedAt: time.Now()}
	}
	rows := []model.UsageLog{row("a", org, &teamA), row("b", org, &teamB), row("free", org, nil), row("elsewhere", other, &teamC)}
	require.NoError(t, db.Create(&rows).Error)
	h := NewUsageHandler(db, "", nil)

	serve := func(role string, team int64, fn func(c *gin.Context)) *httptest.ResponseRecorder {
		c, w := newTestContext(t, http.MethodGet, "/admin/api/usage", nil)
		setAdminContext(c, 1, 1, role)
		c.Set("team_id", team)
		c.Set("org_id", org)
		fn(c)
		return w
	}
	type listed struct {
		RequestID    string  `json:"request_id"`
		Cost         float64 `json:"cost"`
		BillableCost float64 `json:"billable_cost"`
	}
	list := func(role string, team int64) []listed {
		w := serve(role, team, h.List)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			Data []listed `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		sort.Slice(resp.Data, func(i, j int) bool { return resp.Data[i].RequestID < resp.Data[j].RequestID })
		return resp.Data
	}
	ids := func(rows []listed) []string {
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.RequestID)
		}
		return out
	}

	// The request carries an organization, which scopes the platform admin too.
	assert.Equal(t, []string{"a", "b", "free"}, ids(list(model.RoleAdmin, 0)))
	orgAdmin := list(model.RoleOrgAdmin, 0)
	assert.Equal(t, []string{"a", "b", "free"}, ids(orgAdmin), "the role, not a team membership, is what widens the scope — to the organization, not past it")
	for _, r := range orgAdmin {
		assert.Equal(t, r.BillableCost, r.Cost, "%s: the whole organization, on the billable basis", r.RequestID)
	}
	assert.Equal(t, []string{"a", "b", "free"}, ids(list(model.RoleOrgAdmin, teamA)))
	assert.Equal(t, []string{"a"}, ids(list(model.RoleMember, teamA)))
	assert.Empty(t, ids(list(model.RoleViewer, 0)), "no team, no rows")

	get := func(role string, team int64, id int64) int {
		w := serve(role, team, func(c *gin.Context) {
			c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(id, 10)}}
			h.Get(c)
		})
		return w.Code
	}
	assert.Equal(t, http.StatusOK, get(model.RoleOrgAdmin, 0, rows[1].ID), "another team's row, inside the organization")
	assert.Equal(t, http.StatusNotFound, get(model.RoleOrgAdmin, 0, rows[3].ID), "another organization's row")
	assert.Equal(t, http.StatusOK, get(model.RoleMember, teamA, rows[0].ID))
	assert.Equal(t, http.StatusNotFound, get(model.RoleMember, teamA, rows[1].ID))
	assert.Equal(t, http.StatusNotFound, get(model.RoleViewer, 0, rows[0].ID))
}

// The fallback and retry statistics scope their queries by applyTeamScope
// alone, with no applyOrgScope after it. An org admin, who has no team to be
// filtered by, must get their organization's rows there — not the whole
// instance's.
func TestApplyTeamScope_OnItsOwnStopsAtTheOrganization(t *testing.T) {
	t.Parallel()
	db := setupUsagePricingDB(t)
	org, other := int64(1), int64(2)
	teamA, teamC := int64(10), int64(30)
	row := func(id string, org int64, team *int64) model.UsageLog {
		return model.UsageLog{RequestID: id, ModelRequested: "m", ModelUsed: "m", RouteType: "openai", StatusCode: 200,
			Cost: 1, BillableCost: 2, Currency: "CNY", OrgID: &org, TeamID: team, CreatedAt: time.Now()}
	}
	require.NoError(t, db.Create(&[]model.UsageLog{
		row("a", org, &teamA), row("free", org, nil), row("elsewhere", other, &teamC),
	}).Error)

	c, _ := newTestContext(t, http.MethodGet, "/", nil)
	for _, tc := range []struct {
		role string
		team int64
		want []string
	}{
		{model.RoleAdmin, 0, []string{"a", "elsewhere", "free"}},
		{model.RoleOrgAdmin, 0, []string{"a", "free"}},
		{model.RoleOrgAdmin, teamA, []string{"a", "free"}},
		{model.RoleMember, teamA, []string{"a"}},
		{model.RoleMember, 0, nil},
		{model.RoleViewer, 0, nil},
	} {
		setAdminContext(c, 1, 1, tc.role)
		c.Set("team_id", tc.team)
		c.Set("org_id", org)
		var logs []model.UsageLog
		require.NoError(t, applyTeamScope(db.WithContext(c.Request.Context()).Model(&model.UsageLog{}), c).
			Order("request_id").Find(&logs).Error, "role %q", tc.role)
		var got []string
		for _, l := range logs {
			got = append(got, l.RequestID)
		}
		assert.Equal(t, tc.want, got, "role %q, team %d", tc.role, tc.team)
	}
}

// The list filters are table-qualified; every filter at once must still select the
// same rows (fixture rows A and B: model-a, anthropic, cache read, key 1, team 7).
func TestUsageList_AllFiltersTogether(t *testing.T) {
	t.Parallel()
	_, h := cacheBreakdownDB(t)
	today := time.Now().Format("2006-01-02")
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	path := "/admin/api/usage?start_date=" + yesterday + "&end_date=" + today +
		"&model=model-a&team_id=7&api_key_id=1&has_cache_read=true&status=2xx&route_type=anthropic"
	w := doGet(t, path, h.List)
	var resp struct {
		Data       []map[string]any `json:"data"`
		Pagination struct {
			Total int64 `json:"total"`
		} `json:"pagination"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, int64(2), resp.Pagination.Total)
	require.Len(t, resp.Data, 2)
	for _, r := range resp.Data {
		assert.Equal(t, "model-a", r["model_requested"])
		assert.Equal(t, "anthropic", r["route_type"])
		assert.Greater(t, r["cache_read_tokens"].(float64), 0.0)
	}
}

// status=error (dashboard health-band drill-down) matches every failed row,
// 4xx and 5xx alike — the single-value alternative to switching 4xx/5xx by hand.
func TestUsageList_StatusErrorFilter(t *testing.T) {
	t.Parallel()
	db := setupUsagePricingDB(t)
	h := NewUsageHandler(db, "", nil)
	now := time.Now()
	row := func(status int) model.UsageLog {
		return model.UsageLog{RouteType: "api", ModelRequested: "m", ModelUsed: "m",
			InputTokens: 10, OutputTokens: 2, Cost: 0.01, BillableCost: 0.01,
			Currency: "CNY", StatusCode: status, CreatedAt: now}
	}
	rows := []model.UsageLog{row(200), row(400), row(429), row(502)}
	require.NoError(t, db.Create(&rows).Error)

	w := doGet(t, "/admin/api/usage?status=error", h.List)
	var resp struct {
		Data []map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Data, 3)
	for _, r := range resp.Data {
		assert.GreaterOrEqual(t, r["status_code"].(float64), 400.0)
	}
}

// A failing aggregate must surface as an error, not as a zeroed report that reads
// like "no traffic" — the unchecked scans used to answer 200 with zeros or [].
func TestUsageAggregates_QueryFailure_Is500NotEmptySuccess(t *testing.T) {
	t.Parallel()
	db, h := templateStatsDB(t)
	require.NoError(t, db.Exec("DROP TABLE usage_logs").Error)

	handlers := map[string]func(c *gin.Context){
		"stats":     h.Stats,
		"daily":     h.DailyTrend,
		"models":    h.ModelDistribution,
		"teams":     h.TeamStats,
		"templates": h.TemplateStats,
		"export":    h.ReconciliationExport,
	}
	for name, fn := range handlers {
		w := doGetScoped("/admin/api/usage/x", 0, fn)
		assert.Equal(t, http.StatusInternalServerError, w.Code, "%s: body=%s", name, w.Body.String())
	}
	w := doGetScoped("/admin/api/usage/x?by=project", 0, h.Attribution)
	assert.Equal(t, http.StatusInternalServerError, w.Code, "attribution: body=%s", w.Body.String())
}
