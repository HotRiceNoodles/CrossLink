package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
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

// Regression for §9.2 #18, #25, #26, #31, #19, #29 and routing cost isolation:
// non-admin callers must never receive upstream cache discounts, reconciliation
// upstream/profit/discount columns, plan-pool monthly fees, or upstream routing cost.
func TestUsageEndpoints_NonAdminMasksCacheDiscountsAndReconciliation(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.Team{}, &model.APIKey{}, &model.UsageLog{}))

	teamID, keyID := int64(9), int64(3)
	require.NoError(t, db.Create(&model.Team{ID: teamID, Name: "eng", DisplayName: "Eng", Status: 1}).Error)
	require.NoError(t, db.Create(&model.APIKey{ID: keyID, Name: "eng-key", KeyPrefix: "cl-eng", KeyHash: "h-eng", Status: 1, TeamID: &teamID}).Error)

	now := time.Now().UTC()
	promptDisc, hitDisc := 1.25, 0.35
	promptRow := model.UsageLog{
		RequestID: "pc-1", TeamID: &teamID, APIKeyID: &keyID,
		ModelRequested: "gpt-4o", ModelUsed: "gpt-4o",
		InputTokens: 1000, OutputTokens: 200, CacheReadTokens: 600,
		Cost: 10, BillableCost: 20, CacheDiscount: &promptDisc,
		StatusCode: 200, Currency: "CNY", CreatedAt: now,
	}
	hitRow := model.UsageLog{
		RequestID: "rc-1", TeamID: &teamID, APIKeyID: &keyID,
		ModelRequested: "gpt-4o", ModelUsed: "gpt-4o",
		InputTokens: 100, OutputTokens: 50, CacheHit: true,
		Cost: 1, BillableCost: 2, CacheDiscount: &hitDisc,
		StatusCode: 200, Currency: "CNY", CreatedAt: now,
	}
	require.NoError(t, db.Create(&promptRow).Error)
	require.NoError(t, db.Create(&hitRow).Error)

	h := NewUsageHandler(db, "", nil)
	callJSON := func(path, role string, fn func(*gin.Context), params ...gin.Param) map[string]any {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, path, nil)
		c.Params = params
		c.Set("role_name", role)
		c.Set("team_id", teamID)
		fn(c)
		require.Equal(t, http.StatusOK, w.Code, "path=%s role=%s body=%s", path, role, w.Body.String())
		var out map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out
	}

	// Stats: admin sees discounts; member sees 0 discounts & 0 discount rows while token/hit counts stay intact.
	adminStats := callJSON("/usage/stats", "admin", h.Stats)["data"].(map[string]any)
	assert.InDelta(t, 1.25, adminStats["cache_discount"], 1e-9)
	assert.Equal(t, float64(1), adminStats["cache_discount_rows"])
	assert.InDelta(t, 0.35, adminStats["cache_hit_discount"], 1e-9)
	assert.Equal(t, float64(1), adminStats["cache_hit_discount_rows"])

	memberStats := callJSON("/usage/stats", "member", h.Stats)["data"].(map[string]any)
	assert.Zero(t, memberStats["cache_discount"])
	assert.Zero(t, memberStats["cache_discount_rows"])
	assert.Zero(t, memberStats["cache_hit_discount"])
	assert.Zero(t, memberStats["cache_hit_discount_rows"])
	assert.Equal(t, float64(600), memberStats["cache_read_tokens"], "token counts stay visible")
	assert.Equal(t, float64(1), memberStats["cache_requests"])
	assert.Equal(t, float64(1), memberStats["cache_hit_requests"])

	// DailyTrend, ModelDistribution, TeamStats: cache_discount masked to 0 for non-admin.
	assert.InDelta(t, 1.25, callJSON("/usage/daily?days=7", "admin", h.DailyTrend)["data"].([]any)[0].(map[string]any)["cache_discount"], 1e-9)
	assert.Zero(t, callJSON("/usage/daily?days=7", "member", h.DailyTrend)["data"].([]any)[0].(map[string]any)["cache_discount"])

	assert.InDelta(t, 1.25, callJSON("/usage/models?days=7", "admin", h.ModelDistribution)["data"].([]any)[0].(map[string]any)["cache_discount"], 1e-9)
	assert.Zero(t, callJSON("/usage/models?days=7", "member", h.ModelDistribution)["data"].([]any)[0].(map[string]any)["cache_discount"])

	assert.InDelta(t, 1.25, callJSON("/usage/team-stats?days=7", "admin", h.TeamStats)["data"].([]any)[0].(map[string]any)["cache_discount"], 1e-9)
	assert.Zero(t, callJSON("/usage/team-stats?days=7", "member", h.TeamStats)["data"].([]any)[0].(map[string]any)["cache_discount"])

	// List & Get: cache_discount is nil for non-admin, present for admin.
	memberList := callJSON("/usage?page=1&page_size=10", "member", h.List)["data"].([]any)
	require.Len(t, memberList, 2)
	for _, raw := range memberList {
		assert.Nil(t, raw.(map[string]any)["cache_discount"], "non-admin list must mask cache_discount")
	}
	adminDetail := callJSON("/usage/detail", "admin", h.Get, gin.Param{Key: "id", Value: fmt.Sprint(promptRow.ID)})["data"].(map[string]any)
	assert.InDelta(t, 1.25, adminDetail["cache_discount"], 1e-9)
	memberDetail := callJSON("/usage/detail", "member", h.Get, gin.Param{Key: "id", Value: fmt.Sprint(promptRow.ID)})["data"].(map[string]any)
	assert.Nil(t, memberDetail["cache_discount"])
	assert.InDelta(t, 20.0, memberDetail["cost"], 1e-9)

	// ReconciliationExport: keeps all 14 columns in position, masks upstream/profit/cache_discount for non-admin.
	callCSV := func(role string) []string {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/usage/reconciliation/export?days=30", nil)
		c.Set("role_name", role)
		c.Set("team_id", teamID)
		h.ReconciliationExport(c)
		require.Equal(t, http.StatusOK, w.Code)
		return strings.Split(strings.TrimRight(w.Body.String(), "\n"), "\n")
	}
	adminLines := callCSV("admin")
	require.Len(t, adminLines, 3)
	adminCells := strings.Split(adminLines[2], ",")
	require.Len(t, adminCells, 14)
	assert.Equal(t, "11.0000", adminCells[7]) // upstream_cost
	assert.Equal(t, "22.0000", adminCells[8]) // billable_cost
	assert.Equal(t, "11.0000", adminCells[9]) // profit
	assert.Equal(t, "1.6000", adminCells[13]) // cache_discount

	memberLines := callCSV("member")
	require.Len(t, memberLines, 3)
	memberCells := strings.Split(memberLines[2], ",")
	require.Len(t, memberCells, 14, "column count must stay 14 for position-based CSV parsers")
	assert.Empty(t, memberCells[7], "upstream_cost masked")
	assert.Equal(t, "22.0000", memberCells[8], "billable_cost preserved")
	assert.Equal(t, "-", memberCells[9], "profit masked")
	assert.Empty(t, memberCells[13], "cache_discount masked")
}

func TestUsage_PlanSummary_NonPoolExcludedAndMonthlyFeeMasked(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}, &model.Provider{}, &model.ProviderAccount{}, &model.ProviderModel{}))

	teamID := int64(5)
	poolID, idlePoolID, paygID := int64(11), int64(12), int64(13)
	require.NoError(t, db.Create(&model.Provider{ID: poolID, Name: "pool-active", Status: 1}).Error)
	require.NoError(t, db.Create(&model.Provider{ID: idlePoolID, Name: "pool-idle", Status: 1}).Error)
	require.NoError(t, db.Create(&model.Provider{ID: paygID, Name: "payg-only", Status: 1}).Error)
	require.NoError(t, db.Create(&model.ProviderAccount{ProviderID: poolID, Name: "a1", APIKey: "k", Status: 1, Weight: 100, Priority: 1, QuotaConfig: datatypes.JSON(`{"monthly_fee":120}`), ExtraHeaders: datatypes.JSON(`{}`)}).Error)
	require.NoError(t, db.Create(&model.ProviderAccount{ProviderID: idlePoolID, Name: "b1", APIKey: "k", Status: 1, Weight: 100, Priority: 1, QuotaConfig: datatypes.JSON(`{"monthly_fee":80}`), ExtraHeaders: datatypes.JSON(`{}`)}).Error)
	// Both the real pools and the pay-as-you-go provider map glm-5.
	for _, pid := range []int64{poolID, idlePoolID, paygID} {
		require.NoError(t, db.Create(&model.ProviderModel{ProviderID: pid, ModelName: "glm-5", ProviderModel: "glm-5", Status: 1}).Error)
	}
	acctID := int64(1)
	now := time.Now().UTC()
	require.NoError(t, db.Create(&model.UsageLog{
		ProviderID: &poolID, ProviderAccountID: &acctID, TeamID: &teamID, RouteType: "openai",
		ModelRequested: "glm-5", ModelUsed: "glm-5", StatusCode: 200, Cost: 0, CreatedAt: now,
	}).Error)
	require.NoError(t, db.Create(&model.UsageLog{
		ProviderID: &paygID, ProviderAccountID: nil, TeamID: &teamID, RouteType: "openai",
		ModelRequested: "glm-5", ModelUsed: "glm-5", StatusCode: 200, PlanOverflow: true, Cost: 3.0, BillableCost: 4.5, CreatedAt: now,
	}).Error)

	h := NewUsageHandler(db, "", nil)
	queryPools := func(role, query string) []planPoolView {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/usage/plan-summary"+query, nil)
		c.Set("role_name", role)
		c.Set("team_id", teamID)
		h.PlanSummary(c)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var resp struct {
			Data struct {
				Pools []planPoolView `json:"pools"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		return resp.Data.Pools
	}

	// Non-plan-pool provider (payg, 0 accounts, 0 pool traffic) must return [] instead of misattributed overflow.
	assert.Empty(t, queryPools("admin", "?provider_id=13"))
	assert.Empty(t, queryPools("admin", "?provider_id=abc"))

	// Real plan pool with 0 in-plan traffic but configured accounts must still appear with its overflow attribution.
	idlePools := queryPools("admin", "?provider_id=12")
	require.Len(t, idlePools, 1)
	assert.Equal(t, int64(1), idlePools[0].OverflowRequests)
	assert.InDelta(t, 80.0, idlePools[0].MonthlyFee, 1e-9)

	// MonthlyFee is masked to 0 for non-admin callers while overflow_cost (billable) stays intact.
	adminPools := queryPools("admin", "?provider_id=11")
	require.Len(t, adminPools, 1)
	assert.InDelta(t, 120.0, adminPools[0].MonthlyFee, 1e-9)
	assert.InDelta(t, 4.5, adminPools[0].OverflowCost, 1e-9)

	memberPools := queryPools("member", "?provider_id=11")
	require.Len(t, memberPools, 1)
	assert.Zero(t, memberPools[0].MonthlyFee, "non-admin must not see platform monthly_fee")
	assert.InDelta(t, 4.5, memberPools[0].OverflowCost, 1e-9)
}

func TestUsage_DefaultWindowConsistencyAndDeterministicPagination(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

	// Old row beyond the 30-day default window.
	require.NoError(t, db.Create(&model.UsageLog{
		RequestID: "old-req-45", SessionID: "old-sess-45",
		ModelRequested: "gpt-4o", ModelUsed: "gpt-4o", StatusCode: 200,
		CreatedAt: time.Now().UTC().AddDate(0, 0, -45),
	}).Error)

	// 5 rows sharing the exact same timestamp for secondary-sort pagination check.
	tieTime := time.Now().UTC().Truncate(time.Second)
	for i := 0; i < 5; i++ {
		require.NoError(t, db.Create(&model.UsageLog{
			RequestID:      fmt.Sprintf("tie-%d", i),
			ModelRequested: "gpt-4o", ModelUsed: "gpt-4o", StatusCode: 200,
			CreatedAt: tieTime,
		}).Error)
	}

	h := NewUsageHandler(db, "", nil)
	statsTotal := func(path string) int64 {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, path, nil)
		c.Set("role_name", "admin")
		h.Stats(c)
		require.Equal(t, http.StatusOK, w.Code)
		var resp struct {
			Data struct {
				TotalRequests int64 `json:"total_requests"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		return resp.Data.TotalRequests
	}

	// Stats matches List: default window excludes 45d-old row, exact request_id / session_id bypasses it.
	assert.Equal(t, int64(5), statsTotal("/usage/stats"))
	assert.Equal(t, int64(1), statsTotal("/usage/stats?request_id=old-req-45"))
	assert.Equal(t, int64(1), statsTotal("/usage/stats?session_id=old-sess-45"))

	// Paginating 5 same-timestamp rows with page_size=2 yields strictly descending IDs without gaps or duplicates.
	var seenIDs []int64
	for page := 1; page <= 3; page++ {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/usage?page=%d&page_size=2", page), nil)
		c.Set("role_name", "admin")
		h.List(c)
		require.Equal(t, http.StatusOK, w.Code)
		var resp struct {
			Data []struct {
				ID int64 `json:"id"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		for _, r := range resp.Data {
			seenIDs = append(seenIDs, r.ID)
		}
	}
	require.Len(t, seenIDs, 5)
	for i := 1; i < len(seenIDs); i++ {
		assert.Greater(t, seenIDs[i-1], seenIDs[i], "tie-breaker id DESC must keep pagination deterministic")
	}
}

func TestRoutingStats_MasksCostForNonAdmin(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.Provider{}, &model.ProviderModel{}, &model.UsageLog{}))

	pid, tid := int64(1), int64(9)
	require.NoError(t, db.Create(&model.Provider{ID: pid, Name: "p1", DisplayName: "P1", Status: 1}).Error)
	require.NoError(t, db.Create(&model.ProviderModel{ProviderID: pid, ModelName: "glm-5", ProviderModel: "glm-5", Weight: 100, Status: 1}).Error)
	require.NoError(t, db.Create(&model.UsageLog{
		ProviderID: &pid, TeamID: &tid, ModelRequested: "glm-5", ModelUsed: "glm-5",
		Cost: 10, BillableCost: 18, StatusCode: 200, CreatedAt: time.Now().UTC(),
	}).Error)

	rh := NewRoutingHandler(db, repository.NewProviderModelRepo(db))
	fetchCost := func(role string) float64 {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/routing/stats?model=glm-5&days=7", nil)
		c.Set("role_name", role)
		c.Set("team_id", tid)
		rh.Stats(c)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var resp struct {
			Providers []routingDistRow `json:"providers"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Len(t, resp.Providers, 1)
		return resp.Providers[0].Cost
	}

	assert.InDelta(t, 10.0, fetchCost("admin"), 1e-9)
	assert.InDelta(t, 18.0, fetchCost("member"), 1e-9)
}

func TestUsageP2_PaginationExcludeTestRoutingDatesSessionsAndReconJSON(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.Team{}, &model.APIKey{}, &model.Provider{}, &model.ProviderModel{}, &model.UsageLog{}))

	team1, team2 := int64(1), int64(2)
	key1, key2 := int64(11), int64(12)
	pid := int64(1)
	require.NoError(t, db.Create(&model.Team{ID: team1, Name: "t1", DisplayName: "Team One", Status: 1}).Error)
	require.NoError(t, db.Create(&model.Team{ID: team2, Name: "t2", DisplayName: "Team Two", Status: 1}).Error)
	require.NoError(t, db.Create(&model.APIKey{ID: key1, Name: "k1", KeyPrefix: "cl-1", KeyHash: "h1", Status: 1, TeamID: &team1}).Error)
	require.NoError(t, db.Create(&model.APIKey{ID: key2, Name: "k2", KeyPrefix: "cl-2", KeyHash: "h2", Status: 1, TeamID: &team2}).Error)
	require.NoError(t, db.Create(&model.Provider{ID: pid, Name: "p1", DisplayName: "P1", Status: 1}).Error)
	require.NoError(t, db.Create(&model.ProviderModel{ProviderID: pid, ModelName: "m-01", ProviderModel: "m-01", Weight: 100, Status: 1}).Error)

	// Stamped in the statistics timezone, the zone the handlers below read
	// calendar days in. SQLite compares timestamps as text: rows in UTC and
	// day bounds in another zone only agree while both zones show the same
	// date — in UTC+8, from eight in the morning.
	now := time.Now().In(statsLoc)
	// Seed 12 models + 1 test route row + 2 sessions + 1 no-session row.
	for i := 1; i <= 12; i++ {
		m := fmt.Sprintf("m-%02d", i)
		require.NoError(t, db.Create(&model.UsageLog{
			ProviderID: &pid, TeamID: &team1, APIKeyID: &key1, SessionID: "sess-a",
			RouteType: "openai", ModelRequested: m, ModelUsed: m,
			InputTokens: 100, OutputTokens: 50, Cost: float64(i), BillableCost: float64(i) * 2,
			StatusCode: 200, Currency: "CNY", CreatedAt: now,
		}).Error)
	}
	require.NoError(t, db.Create(&model.UsageLog{
		ProviderID: &pid, TeamID: &team2, APIKeyID: &key2, SessionID: "sess-b",
		RouteType: "playground", ModelRequested: "m-01", ModelUsed: "m-01",
		InputTokens: 50, OutputTokens: 10, Cost: 0.5, BillableCost: 1.0,
		StatusCode: 200, Currency: "CNY", CreatedAt: now.AddDate(0, 0, -5),
	}).Error)
	// The playground logs image and audio requests under their own route types:
	// exclude_test must drop them too, not only the plain "playground" chat rows.
	for i, rt := range []string{"playground_image", "playground_audio"} {
		require.NoError(t, db.Create(&model.UsageLog{
			ProviderID: &pid, TeamID: &team2, APIKeyID: &key2, SessionID: "sess-c",
			RouteType: rt, ModelRequested: "m-13", ModelUsed: "m-13",
			InputTokens: 70, OutputTokens: 30, Cost: 0.2, BillableCost: 0.4,
			StatusCode: 200, Currency: "CNY", CreatedAt: now.Add(time.Duration(i) * time.Hour),
		}).Error)
	}
	require.NoError(t, db.Create(&model.UsageLog{
		ProviderID: &pid, TeamID: &team1, APIKeyID: &key1, SessionID: "",
		RouteType: "openai", ModelRequested: "m-01", ModelUsed: "m-01",
		InputTokens: 10, OutputTokens: 10, Cost: 0.1, BillableCost: 0.2,
		StatusCode: 200, Currency: "CNY", CreatedAt: now,
	}).Error)

	h := NewUsageHandler(db, "", nil)

	// 1. /usage/models pagination (>10 models) + exclude_test
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/usage/models?days=30&limit=5&page=2&exclude_test=true", nil)
	c.Set("role_name", "admin")
	h.ModelDistribution(c)
	require.Equal(t, http.StatusOK, w.Code)
	var mResp struct {
		Data       []ModelDist `json:"data"`
		Pagination struct {
			Total    int64 `json:"total"`
			Page     int   `json:"page"`
			PageSize int   `json:"page_size"`
		} `json:"pagination"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &mResp))
	assert.Equal(t, int64(12), mResp.Pagination.Total)
	assert.Len(t, mResp.Data, 5)

	// 2. /usage/team-stats pagination + exclude_test excludes team2's playground row
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/usage/team-stats?days=30&exclude_test=true", nil)
	c.Set("role_name", "admin")
	h.TeamStats(c)
	require.Equal(t, http.StatusOK, w.Code)
	var tResp struct {
		Data       []TeamStat `json:"data"`
		Pagination struct {
			Total int64 `json:"total"`
		} `json:"pagination"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &tResp))
	assert.Equal(t, int64(1), tResp.Pagination.Total, "exclude_test drops every playground variant of team2")
	require.Len(t, tResp.Data, 1)
	assert.Equal(t, int(team1), tResp.Data[0].TeamID)
	/* Without the switch the playground rows stay in: the filter is the only thing removing team2 */
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/usage/team-stats?days=30", nil)
	c.Set("role_name", "admin")
	h.TeamStats(c)
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &tResp))
	assert.Equal(t, int64(2), tResp.Pagination.Total)

	// 3. /routing/stats supports start_date/end_date + team_id/api_key_id + exclude_test
	rh := NewRoutingHandler(db, repository.NewProviderModelRepo(db))
	today := now.In(statsLoc).Format("2006-01-02")
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/routing/stats?model=m-01&start_date="+today+"&end_date="+today+"&team_id=1&api_key_id=11", nil)
	c.Set("role_name", "admin")
	rh.Stats(c)
	require.Equal(t, http.StatusOK, w.Code)
	var rResp struct {
		TotalRequests int64  `json:"total_requests"`
		StartDate     string `json:"start_date"`
		EndDate       string `json:"end_date"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &rResp))
	assert.Equal(t, int64(2), rResp.TotalRequests, "m-01 today for team1+key1 has 2 rows (playground row is 5d ago + team2)")
	assert.Equal(t, today, rResp.StartDate)

	// 4. /usage/sessions server-side aggregation + pagination + sort + without_session_count
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/usage/sessions?page=1&page_size=1&sort=requests", nil)
	c.Set("role_name", "admin")
	h.Sessions(c)
	require.Equal(t, http.StatusOK, w.Code)
	var sResp struct {
		Data                []usageSessionRow `json:"data"`
		WithoutSessionCount int64             `json:"without_session_count"`
		Pagination          struct {
			Total int64 `json:"total"`
		} `json:"pagination"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &sResp))
	assert.Equal(t, int64(3), sResp.Pagination.Total, "sess-a, sess-b and the image/audio playground session sess-c")
	assert.Equal(t, int64(1), sResp.WithoutSessionCount)
	require.Len(t, sResp.Data, 1)
	assert.Equal(t, "sess-a", sResp.Data[0].SessionID)
	assert.Equal(t, int64(12), sResp.Data[0].Requests)
	assert.Equal(t, "k1", sResp.Data[0].APIKeyName)
	assert.Equal(t, "Team One", sResp.Data[0].TeamName)

	// 5. /usage/reconciliation JSON preview supports arbitrary start_date/end_date & non-admin masking
	past := now.AddDate(0, 0, -5).In(statsLoc).Format("2006-01-02")
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/usage/reconciliation?start_date="+past+"&end_date="+past, nil)
	c.Set("role_name", "admin")
	h.ReconciliationPreview(c)
	require.Equal(t, http.StatusOK, w.Code)
	var recResp struct {
		Data struct {
			StartDate string              `json:"start_date"`
			EndDate   string              `json:"end_date"`
			CostBasis string              `json:"cost_basis"`
			Rows      []reconciliationRow `json:"rows"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &recResp))
	assert.Equal(t, past, recResp.Data.StartDate)
	assert.Equal(t, past, recResp.Data.EndDate)
	assert.Equal(t, "dual", recResp.Data.CostBasis)
	require.Len(t, recResp.Data.Rows, 1)
	require.NotNil(t, recResp.Data.Rows[0].APIKeyID)
	assert.Equal(t, key2, *recResp.Data.Rows[0].APIKeyID)
	require.NotNil(t, recResp.Data.Rows[0].UpstreamCost)

	// Non-admin preview masks upstream_cost / profit / cache_discount
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/usage/reconciliation?start_date="+past+"&end_date="+past, nil)
	c.Set("role_name", "member")
	c.Set("team_id", team2)
	h.ReconciliationPreview(c)
	require.Equal(t, http.StatusOK, w.Code)
	var nonAdminRec struct {
		Data struct {
			CostBasis string              `json:"cost_basis"`
			Rows      []reconciliationRow `json:"rows"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &nonAdminRec))
	assert.Equal(t, "billable", nonAdminRec.Data.CostBasis)
	require.Len(t, nonAdminRec.Data.Rows, 1)
	assert.Nil(t, nonAdminRec.Data.Rows[0].UpstreamCost)
	assert.Nil(t, nonAdminRec.Data.Rows[0].Profit)
	assert.Nil(t, nonAdminRec.Data.Rows[0].CacheDiscount)
}

func TestUsage_ReconciliationExport_CSVEscapingAndDaysCap(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.APIKey{}, &model.UsageLog{}))

	keyComma, keyFormula := int64(1), int64(2)
	require.NoError(t, db.Create(&model.APIKey{ID: keyComma, Name: `prod, "main"`, KeyPrefix: "cl-c", KeyHash: "h1", Status: 1}).Error)
	require.NoError(t, db.Create(&model.APIKey{ID: keyFormula, Name: "=SUM(A1)", KeyPrefix: "cl-f", KeyHash: "h2", Status: 1}).Error)

	now := time.Now().UTC()
	require.NoError(t, db.Create(&model.UsageLog{
		ModelUsed: "gpt-4o", APIKeyID: &keyComma, Cost: 1, BillableCost: 2, Currency: "CNY", StatusCode: 200, CreatedAt: now,
	}).Error)
	require.NoError(t, db.Create(&model.UsageLog{
		ModelUsed: "gpt-4o", APIKeyID: &keyFormula, Cost: 1, BillableCost: 1.5, Currency: "CNY", StatusCode: 200, CreatedAt: now,
	}).Error)
	// Row older than reconciliationMaxDays (366) must be excluded even if days=9999 is requested.
	require.NoError(t, db.Create(&model.UsageLog{
		ModelUsed: "ancient-model", APIKeyID: &keyComma, Cost: 9, BillableCost: 9, Currency: "CNY", StatusCode: 200, CreatedAt: now.AddDate(0, 0, -500),
	}).Error)

	h := NewUsageHandler(db, "", nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/usage/reconciliation/export?days=9999", nil)
	c.Set("role_name", "admin")
	h.ReconciliationExport(c)

	require.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	wantStart := time.Now().AddDate(0, 0, -reconciliationMaxDays).Format("2006-01-02")
	assert.Contains(t, body, "# 日期范围: "+wantStart+" ~ ", "days > reconciliationMaxDays must be clamped")
	assert.NotContains(t, body, "ancient-model", "rows beyond the capped window must not be exported")
	assert.Contains(t, body, `"prod, ""main""",cl-c,gpt-4o`, "commas and quotes in key names must be RFC-4180 escaped")
	assert.Contains(t, body, `"'=SUM(A1)",cl-f,gpt-4o`, "leading formula characters must be neutralized")
}

// When two plan pools share the same model, overflow rows stamped with
// plan_overflow_from_provider_id must attribute ONLY to their originating pool
// instead of double-counting across both pools; legacy NULL rows keep the
// model-based fallback.
func TestUsage_PlanSummary_MultiPoolExactOverflowAttribution(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}, &model.Provider{}, &model.ProviderAccount{}, &model.ProviderModel{}))

	poolA, poolB, payg := int64(21), int64(22), int64(23)
	require.NoError(t, db.Create(&model.Provider{ID: poolA, Name: "pool-a", Status: 1}).Error)
	require.NoError(t, db.Create(&model.Provider{ID: poolB, Name: "pool-b", Status: 1}).Error)
	require.NoError(t, db.Create(&model.Provider{ID: payg, Name: "payg", Status: 1}).Error)
	require.NoError(t, db.Create(&model.ProviderAccount{ProviderID: poolA, Name: "a1", APIKey: "k1", Status: 1, Weight: 100, Priority: 1, QuotaConfig: datatypes.JSON(`{}`), ExtraHeaders: datatypes.JSON(`{}`)}).Error)
	require.NoError(t, db.Create(&model.ProviderAccount{ProviderID: poolB, Name: "b1", APIKey: "k2", Status: 1, Weight: 100, Priority: 1, QuotaConfig: datatypes.JSON(`{}`), ExtraHeaders: datatypes.JSON(`{}`)}).Error)
	// Both pools serve the same model glm-5.
	require.NoError(t, db.Create(&model.ProviderModel{ProviderID: poolA, ModelName: "glm-5", ProviderModel: "glm-5", Status: 1}).Error)
	require.NoError(t, db.Create(&model.ProviderModel{ProviderID: poolB, ModelName: "glm-5", ProviderModel: "glm-5", Status: 1}).Error)

	acctA, acctB := int64(1), int64(2)
	now := time.Now().UTC()
	// Pool A: 2 in-plan + 3 exact overflows ($6). Pool B: 1 in-plan + 1 exact overflow ($1.5).
	for i := 0; i < 2; i++ {
		require.NoError(t, db.Create(&model.UsageLog{ProviderID: &poolA, ProviderAccountID: &acctA, RouteType: "openai", ModelRequested: "glm-5", ModelUsed: "glm-5", StatusCode: 200, CreatedAt: now}).Error)
	}
	require.NoError(t, db.Create(&model.UsageLog{ProviderID: &poolB, ProviderAccountID: &acctB, RouteType: "openai", ModelRequested: "glm-5", ModelUsed: "glm-5", StatusCode: 200, CreatedAt: now}).Error)
	for i := 0; i < 3; i++ {
		origin := poolA
		require.NoError(t, db.Create(&model.UsageLog{ProviderID: &payg, PlanOverflow: true, PlanOverflowFromProviderID: &origin, RouteType: "openai", ModelRequested: "glm-5", ModelUsed: "glm-5", StatusCode: 200, Cost: 2, BillableCost: 2, CreatedAt: now}).Error)
	}
	originB := poolB
	require.NoError(t, db.Create(&model.UsageLog{ProviderID: &payg, PlanOverflow: true, PlanOverflowFromProviderID: &originB, RouteType: "openai", ModelRequested: "glm-5", ModelUsed: "glm-5", StatusCode: 200, Cost: 1.5, BillableCost: 1.5, CreatedAt: now}).Error)

	h := NewUsageHandler(db, "", nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/usage/plan-summary", nil)
	c.Set("role_name", "admin")
	h.PlanSummary(c)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	var resp struct {
		Data struct {
			Pools []planPoolView `json:"pools"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	byID := map[int64]planPoolView{}
	for _, p := range resp.Data.Pools {
		byID[p.ProviderID] = p
	}
	require.Contains(t, byID, poolA)
	require.Contains(t, byID, poolB)
	assert.Equal(t, int64(3), byID[poolA].OverflowRequests, "pool A gets only its own 3 overflows")
	assert.InDelta(t, 6.0, byID[poolA].OverflowCost, 1e-9)
	assert.Equal(t, int64(1), byID[poolB].OverflowRequests, "pool B gets only its own 1 overflow")
	assert.InDelta(t, 1.5, byID[poolB].OverflowCost, 1e-9)
}
