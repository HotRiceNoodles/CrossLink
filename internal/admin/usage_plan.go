package admin

// Plan-pool operations summary (docs/design/coding-token-plan-pool.md §9.2):
// how each Coding / Token Plan pool is holding up over a period — how much
// traffic its accounts served, how much spilled into pay-as-you-go, and
// whether session affinity and the upstream prompt cache are doing their job.
// Everything comes from usage_logs; nothing here reads the runtime stores.

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type planPoolUsageRow struct {
	ProviderID      int64
	Requests        int64
	InPlanRequests  int64
	FailedRequests  int64
	AffinityHits    int64
	CacheReadTokens int64
	InputTokens     int64
}

type planOverflowRow struct {
	OriginProviderID *int64 `gorm:"column:origin_provider_id"`
	ModelRequested   string
	OverflowRequests int64
	OverflowCost     float64
}

type planPoolAccountRow struct {
	ProviderID  int64
	Status      int16
	CooldownFmt *time.Time `gorm:"column:cooldown_until"`
	QuotaConfig []byte     `gorm:"column:quota_config"`
}

type planPoolView struct {
	ProviderID   int64  `json:"provider_id"`
	ProviderName string `json:"provider_name"`
	// Accounts is the persisted state of the pool: enabled rows and rows
	// whose cooldown is still in the future. The live view (quota windows,
	// circuits) is GET /providers/:id/accounts.
	Accounts struct {
		Total       int64 `json:"total"`
		Enabled     int64 `json:"enabled"`
		CoolingDown int64 `json:"cooling_down"`
	} `json:"accounts"`
	// Requests: every request one of the pool's accounts took part in
	// (served or failed). InPlanRequests: the ones it served.
	Requests       int64 `json:"requests"`
	InPlanRequests int64 `json:"in_plan_requests"`
	FailedRequests int64 `json:"failed_requests"`
	// Overflow: requests that started in this pool and were served by
	// pay-as-you-go. A usage row records that a request overflowed, not which
	// pool it came from, so overflow rows are attributed by the model asked
	// for: exact while one pool serves the model, shared when several do.
	OverflowRequests int64   `json:"overflow_requests"`
	OverflowRate     float64 `json:"overflow_rate"`
	OverflowCost     float64 `json:"overflow_cost"`
	MonthlyFee       float64 `json:"monthly_fee"`
	Affinity         struct {
		Hits    int64   `json:"hits"`
		Misses  int64   `json:"misses"`
		HitRate float64 `json:"hit_rate"`
	} `json:"affinity"`
	PromptCache struct {
		HitRate float64 `json:"hit_rate"`
	} `json:"prompt_cache"`
	// InputTokens and CacheReadTokens are the sums behind that rate; a zero
	// input sum means the rate is not defined (no tokens were recorded).
	InputTokens     int64 `json:"input_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
}

// PlanSummary GET /admin/api/usage/plan-summary?provider_id=&start_date=&end_date=
// (default: the last 24 hours).
func (h *UsageHandler) PlanSummary(c *gin.Context) {
	now := time.Now()
	from := now.Add(-24 * time.Hour)
	if start := c.Query("start_date"); start != "" {
		if t, err := time.ParseInLocation("2006-01-02", start, statsLoc); err == nil {
			from = t
		}
	}
	// The upper bound exists only when end_date is given. Without one, "up to
	// now" is simply unbounded: a bound of now would be compared at the
	// driver's millisecond precision and drop rows written in that instant.
	var toUpper *time.Time
	if end := c.Query("end_date"); end != "" {
		if t, err := time.ParseInLocation("2006-01-02", end, statsLoc); err == nil {
			endExclusive := t.AddDate(0, 0, 1)
			toUpper = &endExclusive
		}
	}
	// Each aggregation builds its own query: GORM clause state persists on a
	// reused *gorm.DB (same rule as Stats).
	filtered := func() *gorm.DB {
		q := applyOrgScope(applyTeamScope(
			h.db.WithContext(c.Request.Context()).Model(&model.UsageLog{}), c), c).
			Where("usage_logs.created_at >= ?", from).
			Where("usage_logs.route_type != ?", "test")
		if toUpper != nil {
			q = q.Where("usage_logs.created_at < ?", *toUpper)
		}
		return q
	}
	onlyProvider := c.Query("provider_id")

	var poolRows []planPoolUsageRow
	poolQuery := filtered().
		Where("usage_logs.provider_account_id IS NOT NULL")
	if onlyProvider != "" {
		poolQuery = poolQuery.Where("usage_logs.provider_id = ?", onlyProvider)
	}
	if err := poolQuery.Select(
		"usage_logs.provider_id as provider_id, COUNT(*) as requests, " +
			"COUNT(CASE WHEN usage_logs.status_code = 200 THEN 1 END) as in_plan_requests, " +
			"COUNT(CASE WHEN usage_logs.status_code >= 400 THEN 1 END) as failed_requests, " +
			"COUNT(CASE WHEN usage_logs.affinity_hit THEN 1 END) as affinity_hits, " +
			"COALESCE(SUM(usage_logs.cache_read_tokens), 0) as cache_read_tokens, " +
			"COALESCE(SUM(usage_logs.input_tokens), 0) as input_tokens").
		Group("usage_logs.provider_id").Scan(&poolRows).Error; err != nil {
		internalErr(c, err, "plan pool summary failed")
		return
	}

	// Overflow rows carry the pay-as-you-go provider's id, so they are read
	// without the provider filter. Newer rows record plan_overflow_from_provider_id
	// for exact attribution even when multiple pools share a model; legacy rows
	// (NULL) fall back to model-based attribution below.
	var overflowRows []planOverflowRow
	if err := filtered().
		Where("usage_logs.plan_overflow = ?", true).
		Select("usage_logs.plan_overflow_from_provider_id as origin_provider_id, usage_logs.model_requested as model_requested, COUNT(*) as overflow_requests, " +
			"COALESCE(SUM(" + usageBillableSQL + "), 0) as overflow_cost").
		Group("usage_logs.plan_overflow_from_provider_id, usage_logs.model_requested").Scan(&overflowRows).Error; err != nil {
		internalErr(c, err, "plan pool summary failed")
		return
	}

	views := make(map[int64]*planPoolView, len(poolRows)+1)
	for _, r := range poolRows {
		v := views[r.ProviderID]
		if v == nil {
			v = &planPoolView{ProviderID: r.ProviderID}
			views[r.ProviderID] = v
		}
		v.Requests += r.Requests
		v.InPlanRequests += r.InPlanRequests
		v.FailedRequests += r.FailedRequests
		v.Affinity.Hits += r.AffinityHits
		v.CacheReadTokens += r.CacheReadTokens
		v.InputTokens += r.InputTokens
	}
	if onlyProvider != "" {
		if id := parseID(onlyProvider); id > 0 && views[id] == nil {
			views[id] = &planPoolView{ProviderID: id}
		}
	} else {
		// Ensure pools with 0 in-plan traffic but exact attributed overflow still
		// appear in the summary once accounts/names are loaded below.
		for _, o := range overflowRows {
			if o.OriginProviderID != nil && *o.OriginProviderID > 0 && views[*o.OriginProviderID] == nil {
				views[*o.OriginProviderID] = &planPoolView{ProviderID: *o.OriginProviderID}
			}
		}
	}

	isAdmin := IsAdmin(c)

	// Which pool serves which model: the live, concrete mappings.
	poolIDs := make([]int64, 0, len(views))
	for id := range views {
		poolIDs = append(poolIDs, id)
	}
	modelPools := map[string][]int64{}
	if len(poolIDs) > 0 {
		var mappings []struct {
			ProviderID int64
			ModelName  string
		}
		if err := h.db.WithContext(c.Request.Context()).Table("provider_models").
			Select("provider_id, model_name").
			Where("provider_id IN ? AND status = 1 AND deleted_at IS NULL AND model_name NOT LIKE '%*%'", poolIDs).
			Find(&mappings).Error; err != nil {
			internalErr(c, err, "plan pool summary failed")
			return
		}
		for _, m := range mappings {
			modelPools[m.ModelName] = append(modelPools[m.ModelName], m.ProviderID)
		}
		var names []struct {
			ID   int64
			Name string
		}
		if err := h.db.WithContext(c.Request.Context()).Table("providers").
			Select("id, name").Where("id IN ?", poolIDs).Find(&names).Error; err != nil {
			internalErr(c, err, "plan pool summary failed")
			return
		}
		for _, n := range names {
			if v := views[n.ID]; v != nil {
				v.ProviderName = n.Name
			}
		}
		// Persisted account state and the monthly fee bookkeeping.
		// MonthlyFee is platform procurement bookkeeping (not customer-billable),
		// so it is exposed to admin callers only.
		var accounts []planPoolAccountRow
		if err := h.db.WithContext(c.Request.Context()).Table("provider_accounts").
			Select("provider_id, status, cooldown_until, quota_config").
			Where("provider_id IN ? AND deleted_at IS NULL", poolIDs).Find(&accounts).Error; err == nil {
			for _, a := range accounts {
				v := views[a.ProviderID]
				if v == nil {
					continue
				}
				v.Accounts.Total++
				if a.Status == model.ProviderAccountActive {
					v.Accounts.Enabled++
				}
				if a.CooldownFmt != nil && a.CooldownFmt.After(now) {
					v.Accounts.CoolingDown++
				}
				if isAdmin {
					var quota model.AccountQuotaConfig
					if json.Unmarshal(a.QuotaConfig, &quota) == nil {
						v.MonthlyFee += quota.MonthlyFee
					}
				}
			}
		}
	}
	// A provider explicitly selected via provider_id that has neither pool
	// accounts nor pool-account traffic in the window is not a plan pool (e.g.
	// a pay-as-you-go provider): drop it before attributing overflow rows so
	// pay-as-you-go traffic is never misattributed to it as a pool overflow.
	for id, v := range views {
		if v.Requests == 0 && v.Accounts.Total == 0 {
			delete(views, id)
		}
	}
	for _, o := range overflowRows {
		if o.OriginProviderID != nil && *o.OriginProviderID > 0 {
			if v := views[*o.OriginProviderID]; v != nil {
				v.OverflowRequests += o.OverflowRequests
				v.OverflowCost += o.OverflowCost
			}
			continue
		}
		for _, pid := range modelPools[o.ModelRequested] {
			if v := views[pid]; v != nil {
				v.OverflowRequests += o.OverflowRequests
				v.OverflowCost += o.OverflowCost
			}
		}
	}

	out := make([]*planPoolView, 0, len(views))
	for _, v := range views {
		if served := v.InPlanRequests + v.OverflowRequests; served > 0 {
			v.OverflowRate = float64(v.OverflowRequests) / float64(served)
		}
		v.Affinity.Misses = v.Requests - v.Affinity.Hits
		if v.Affinity.Misses < 0 {
			v.Affinity.Misses = 0
		}
		if v.Requests > 0 {
			v.Affinity.HitRate = float64(v.Affinity.Hits) / float64(v.Requests)
		}
		if v.InputTokens > 0 {
			v.PromptCache.HitRate = float64(v.CacheReadTokens) / float64(v.InputTokens)
		}
		out = append(out, v)
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"server_now": now.UTC(),
		"from":       from.UTC(),
		"to":         windowEnd(now, toUpper),
		"pools":      out,
	}})
}

// windowEnd is the window's effective end for the response: the exclusive
// end_date bound when one was given, else the moment the summary was taken.
func windowEnd(now time.Time, toUpper *time.Time) time.Time {
	if toUpper != nil {
		return toUpper.UTC()
	}
	return now.UTC()
}
