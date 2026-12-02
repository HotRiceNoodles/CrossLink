package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Prompt-cache observability of the usage admin API: the aggregates expose
// the hit count and the signed price adjustment, the list drills down to
// cache-hit requests, and the reconciliation export carries the token split.
//
// Fixture (one key, one team, two models):
//
//	A  model-a  input 1000  read 400  write 100  discount +0.72    prompt cache, priced
//	B  model-a  input  800  read 600  write   0  discount NULL      prompt cache, legacy row
//	C  model-b  input  500  read   0  write   0  discount 0        no cache hit
//	D  model-a  HIT      input 12  output 6    discount 0.054      response cache, 0.5× (list 0.108)
//	E  model-a  HIT      input 12  output 6    discount 0          response cache, list price
//
// The JSON aggregates keep the two caches apart — cache_discount is the
// prompt-cache rows (A, C) only, cache_hit_* the response-cache rows (D, E) —
// while the reconciliation export sums both ("缓存折扣额").
func cacheBreakdownDB(t *testing.T) (*gorm.DB, *UsageHandler) {
	t.Helper()
	db := setupUsagePricingDB(t)
	keyID, teamID := int64(1), int64(7)
	require.NoError(t, db.Create(&model.APIKey{ID: keyID, Name: "k", KeyPrefix: "cl-k", KeyHash: "h1", Status: 1}).Error)
	require.NoError(t, db.AutoMigrate(&model.Team{}))
	require.NoError(t, db.Create(&model.Team{ID: teamID, Name: "cache-team", DisplayName: "cache-team", Status: 1}).Error)
	disc, zero, hitDisc := 0.72, 0.0, 0.054
	now := time.Now()
	rows := []model.UsageLog{
		{RouteType: "anthropic", ModelRequested: "model-a", ModelUsed: "model-a", InputTokens: 1000, OutputTokens: 100,
			CacheReadTokens: 400, CacheCreationTokens: 100, Cost: 1.6, BillableCost: 1.6, CacheDiscount: &disc,
			Currency: "CNY", StatusCode: 200, APIKeyID: &keyID, TeamID: &teamID, CreatedAt: now},
		{RouteType: "anthropic", ModelRequested: "model-a", ModelUsed: "model-a", InputTokens: 800, OutputTokens: 100,
			CacheReadTokens: 600, Cost: 1.0, BillableCost: 1.0,
			Currency: "CNY", StatusCode: 200, APIKeyID: &keyID, TeamID: &teamID, CreatedAt: now.Add(-time.Hour)},
		{RouteType: "openai", ModelRequested: "model-b", ModelUsed: "model-b", InputTokens: 500, OutputTokens: 100,
			Cost: 0.5, BillableCost: 0.5, CacheDiscount: &zero,
			Currency: "CNY", StatusCode: 200, APIKeyID: &keyID, TeamID: &teamID, CreatedAt: now.Add(-2 * time.Hour)},
		{RouteType: "openai", ModelRequested: "model-a", ModelUsed: "model-a", InputTokens: 12, OutputTokens: 6,
			Cost: 0.054, BillableCost: 0.054, CacheDiscount: &hitDisc, CacheHit: true,
			Currency: "CNY", StatusCode: 200, APIKeyID: &keyID, TeamID: &teamID, CreatedAt: now.Add(-3 * time.Hour)},
		{RouteType: "openai", ModelRequested: "model-a", ModelUsed: "model-a", InputTokens: 12, OutputTokens: 6,
			Cost: 0.108, BillableCost: 0.108, CacheDiscount: &zero, CacheHit: true,
			Currency: "CNY", StatusCode: 200, APIKeyID: &keyID, TeamID: &teamID, CreatedAt: now.Add(-4 * time.Hour)},
	}
	require.NoError(t, db.Create(&rows).Error)
	return db, NewUsageHandler(db, "", nil)
}

func doGet(t *testing.T, path string, fn func(c *gin.Context)) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, path, nil)
	setAdminContext(c, 1, 1, "admin")
	fn(c)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	return w
}

// cacheAggregates is the cache column set shared by stats / models / teams.
type cacheAggregates struct {
	InputTokens         int64   `json:"input_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens"`
	CacheRequests       int64   `json:"cache_requests"`
	CacheDiscount       float64 `json:"cache_discount"`
}

func TestUsageStats_CacheBreakdown(t *testing.T) {
	t.Parallel()
	_, h := cacheBreakdownDB(t)
	w := doGet(t, "/admin/api/usage/stats", h.Stats)
	var resp struct {
		Data struct {
			cacheAggregates
			PromptCacheInputTokens int64 `json:"prompt_cache_input_tokens"`
			CacheDiscountRows      int64 `json:"cache_discount_rows"`
			// response-cache share of the same window
			CacheHitRequests     int64   `json:"cache_hit_requests"`
			CacheHitDiscount     float64 `json:"cache_hit_discount"`
			CacheHitDiscountRows int64   `json:"cache_hit_discount_rows"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, int64(2324), resp.Data.InputTokens)
	assert.Equal(t, int64(2300), resp.Data.PromptCacheInputTokens, "upstream-only input (A 1000 + B 800 + C 500), excluding response-cache HIT rows D/E")
	assert.Equal(t, int64(1000), resp.Data.CacheReadTokens, "400 + 600")
	assert.Equal(t, int64(100), resp.Data.CacheCreationTokens)
	assert.Equal(t, int64(2), resp.Data.CacheRequests, "requests with a cache read")
	assert.InDelta(t, 0.72, resp.Data.CacheDiscount, 1e-9, "prompt-cache rows only: the legacy NULL row and both HIT rows are out")
	assert.Equal(t, int64(2), resp.Data.CacheDiscountRows, "prompt-cache rows that recorded a discount (A, C)")
	assert.Equal(t, int64(2), resp.Data.CacheHitRequests, "response-cache HIT rows (D, E)")
	assert.InDelta(t, 0.054, resp.Data.CacheHitDiscount, 1e-9, "D at 0.5× saved 0.054, E at list saved 0")
	assert.Equal(t, int64(2), resp.Data.CacheHitDiscountRows)
}

func TestUsageDaily_CacheBreakdown(t *testing.T) {
	t.Parallel()
	_, h := cacheBreakdownDB(t)
	w := doGet(t, "/admin/api/usage/daily?days=7", h.DailyTrend)
	var resp struct {
		Data []DailyStat `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.Data, "rows.Scan must still match the SELECT column list")
	var requests int64
	var discount float64
	for _, d := range resp.Data {
		requests += d.CacheRequests
		discount += d.CacheDiscount
	}
	assert.Equal(t, int64(2), requests)
	assert.InDelta(t, 0.72, discount, 1e-9)
}

func TestUsageModelDistribution_CacheBreakdown(t *testing.T) {
	t.Parallel()
	_, h := cacheBreakdownDB(t)
	w := doGet(t, "/admin/api/usage/models?days=7", h.ModelDistribution)
	var resp struct {
		Data []ModelDist `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Data, 2)
	byModel := map[string]ModelDist{}
	for _, m := range resp.Data {
		byModel[m.Model] = m
	}
	a := byModel["model-a"]
	assert.Equal(t, int64(1824), a.InputTokens)
	assert.Equal(t, int64(1000), a.CacheReadTokens)
	assert.Equal(t, int64(100), a.CacheCreationTokens)
	assert.Equal(t, int64(2), a.CacheRequests)
	assert.InDelta(t, 0.72, a.CacheDiscount, 1e-9, "prompt-cache share only — model-a's HIT rows (0.054) are not folded in")
	b := byModel["model-b"]
	assert.Equal(t, int64(500), b.InputTokens)
	assert.Zero(t, b.CacheReadTokens)
	assert.Zero(t, b.CacheRequests)
	assert.Zero(t, b.CacheDiscount)
}

func TestUsageTeamStats_UngroupedBucketIsDefaultGroup(t *testing.T) {
	t.Parallel()
	db, h := cacheBreakdownDB(t)
	// A usage log outside any team: that bucket is a known "default group"
	// (users not in any team), not unknown data — the API must return
	// team_id 0 with an empty name so the client can localize the label.
	require.NoError(t, db.Create(&model.UsageLog{RouteType: "openai", ModelRequested: "model-a", ModelUsed: "model-a",
		InputTokens: 30, OutputTokens: 3, Cost: 0.03, BillableCost: 0.03,
		Currency: "CNY", StatusCode: 200, CreatedAt: time.Now()}).Error)
	w := doGet(t, "/admin/api/usage/team-stats?days=7", h.TeamStats)
	var resp struct {
		Data []struct {
			TeamID   int    `json:"team_id"`
			TeamName string `json:"team_name"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Data, 2)
	byID := map[int]string{}
	for _, r := range resp.Data {
		byID[r.TeamID] = r.TeamName
	}
	assert.Equal(t, "cache-team", byID[7])
	assert.Equal(t, "", byID[0], "ungrouped bucket must return an empty name (client localizes it as the default group), never 'Unknown'")
}

func TestUsageTeamStats_CacheBreakdown(t *testing.T) {
	t.Parallel()
	_, h := cacheBreakdownDB(t)
	w := doGet(t, "/admin/api/usage/team-stats?days=7", h.TeamStats)
	var resp struct {
		Data []struct {
			TeamName string `json:"team_name"`
			cacheAggregates
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Data, 1)
	tm := resp.Data[0]
	assert.Equal(t, "cache-team", tm.TeamName)
	assert.Equal(t, int64(2324), tm.InputTokens)
	assert.Equal(t, int64(1000), tm.CacheReadTokens)
	assert.Equal(t, int64(100), tm.CacheCreationTokens)
	assert.Equal(t, int64(2), tm.CacheRequests)
	assert.InDelta(t, 0.72, tm.CacheDiscount, 1e-9, "prompt-cache share only")
}

func TestUsageList_HasCacheReadFilterAndDiscountColumn(t *testing.T) {
	t.Parallel()
	_, h := cacheBreakdownDB(t)
	cases := []struct {
		query string
		want  int
	}{
		{"", 5},
		{"&has_cache_read=true", 2},
		// exact-"true" contract (same as has_fallback): anything else narrows nothing
		{"&has_cache_read=false", 5},
		{"&has_cache_read=1", 5},
	}
	for _, tc := range cases {
		w := doGet(t, "/admin/api/usage?page_size=50"+tc.query, h.List)
		var resp struct {
			Data []map[string]json.RawMessage `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), tc.query)
		require.Len(t, resp.Data, tc.want, tc.query)
		if tc.want == 2 {
			for _, row := range resp.Data {
				assert.Contains(t, row, "cache_discount", "list rows carry cache_discount")
			}
		}
	}
}

func TestUsage_ReconciliationExport_CacheColumns(t *testing.T) {
	t.Parallel()
	_, h := cacheBreakdownDB(t)
	w := doGet(t, "/admin/api/usage/reconciliation/export?days=30", h.ReconciliationExport)
	lines := strings.Split(strings.TrimRight(w.Body.String(), "\n"), "\n")
	require.GreaterOrEqual(t, len(lines), 4)
	header := strings.TrimPrefix(lines[1], "\ufeff")
	assert.Equal(t, "Key名称,Key前缀,模型,请求数,Input Tokens,Output Tokens,图片数,上游成本,计费成本,利润,币种,缓存读取Token,缓存写入Token,缓存折扣额", header,
		"the cache columns are appended after the historical ones")
	// Row order is billable_cost DESC: model-a (2.6) then model-b (0.5).
	a := strings.Split(lines[2], ",")
	require.GreaterOrEqual(t, len(a), 14)
	assert.Equal(t, "1000", a[11], "model-a cache_read_tokens = 400 + 600")
	assert.Equal(t, "100", a[12], "model-a cache_creation_tokens")
	assert.Equal(t, "0.7740", a[13], "model-a discount sums both caches: prompt-cache A 0.72 + HIT D 0.054 + HIT E 0 (legacy B is NULL and skipped by SUM)")
	b := strings.Split(lines[3], ",")
	assert.Equal(t, "0", b[11])
	assert.Equal(t, "0", b[12])
	assert.Equal(t, "0.0000", b[13], "model-b recorded a discount of exactly 0")
}

// A group whose rows all predate the cache_discount column exports an empty
// cell — "nothing recorded" — rather than a 0 that reads as "no saving".
func TestUsage_ReconciliationExport_CacheDiscountEmptyWhenNothingRecorded(t *testing.T) {
	t.Parallel()
	db, h := cacheBreakdownDB(t)
	require.NoError(t, db.Model(&model.UsageLog{}).Where("1 = 1").Update("cache_discount", nil).Error)
	w := doGet(t, "/admin/api/usage/reconciliation/export?days=30", h.ReconciliationExport)
	lines := strings.Split(strings.TrimRight(w.Body.String(), "\n"), "\n")
	require.GreaterOrEqual(t, len(lines), 4)
	for _, line := range lines[2:] {
		cells := strings.Split(line, ",")
		require.GreaterOrEqual(t, len(cells), 14)
		assert.Empty(t, cells[len(cells)-1], "no row recorded a discount: %q", line)
	}
}
