package admin

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
)

// PATReadHandler serves the PAT-authenticated read-only routes
// (/admin/api/pat/*). Keys is implemented (T7); others T8-T9.
type PATReadHandler struct {
	keyLister   PATKeyLister
	usageSummer UsageSummer
	agg         usageAggregator
	budgetSpent BudgetSpent
	health      PATHealth
	version     string
}

// PATKeyLister is the consumer-side interface for listing keys.
type PATKeyLister interface {
	List(ctx context.Context, orgID int64) ([]model.APIKey, error)
	ListByTeam(ctx context.Context, teamID int64) ([]model.APIKey, error)
}

// UsageAgg holds per-key usage totals for the current UTC day.
type UsageAgg struct {
	Requests int64
	Tokens   int64
	Cost     float64
}

// patCostSQL is the cost the PAT read routes sum: the upstream one for the
// platform admin, the customer-billable one for everyone else — the basis of
// /usage and of DataLens (ux-governance-plan §18).
func patCostSQL(c *gin.Context) string {
	if IsAdmin(c) {
		return "cost"
	}
	return usageBillableSQL
}

// UsageSummer aggregates today's usage per API key. billable selects the
// customer-billable cost over the upstream one.
type UsageSummer interface {
	TodayByKey(ctx context.Context, keyIDs []int64, costSQL string) (map[int64]UsageAgg, error)
}

// DailyAgg holds one day's usage totals.
type DailyAgg struct {
	Date     string
	Requests int64
	Tokens   int64
	Cost     float64
}

// usageAggregator aggregates usage_logs by day (consumer-side interface).
type usageAggregator interface {
	// orgID scopes the aggregation to one org; 0 = unscoped (admin view).
	DailySummary(ctx context.Context, orgID int64, costSQL string, since time.Time) ([]DailyAgg, error)
}

// teamScopedAggregator is the team-narrowing capability of an usageAggregator
// (the production GormUsageAggregator has it). A caller limited to a team
// must never be served by an aggregator that cannot narrow.
type teamScopedAggregator interface {
	DailySummaryForTeam(ctx context.Context, orgID, teamID int64, costSQL string, since time.Time) ([]DailyAgg, error)
}

// GormUsageAggregator is the real usageAggregator backed by usage_logs.
// SQL shape follows UsageHandler.DailyTrend: DATE(created_at) bucketing.
type GormUsageAggregator struct {
	DB *gorm.DB
}

func (a *GormUsageAggregator) DailySummary(ctx context.Context, orgID int64, costSQL string, since time.Time) ([]DailyAgg, error) {
	return a.dailySummary(ctx, orgID, nil, costSQL, since)
}

func (a *GormUsageAggregator) DailySummaryForTeam(ctx context.Context, orgID, teamID int64, costSQL string, since time.Time) ([]DailyAgg, error) {
	return a.dailySummary(ctx, orgID, &teamID, costSQL, since)
}

func (a *GormUsageAggregator) dailySummary(ctx context.Context, orgID int64, teamID *int64, costSQL string, since time.Time) ([]DailyAgg, error) {
	var rows []DailyAgg
	bucketExpr := dayBucketExpr(a.DB.Dialector.Name(), "created_at")
	q := a.DB.WithContext(ctx).
		Table("usage_logs").
		Select(bucketExpr+" as date, COUNT(*) as requests, COALESCE(SUM(input_tokens + output_tokens), 0) as tokens, COALESCE(SUM("+costSQL+"), 0) as cost").
		Where("created_at >= ?", since)
	if orgID > 0 {
		q = q.Where("org_id = ?", orgID)
	}
	if teamID != nil {
		q = q.Where("team_id = ?", *teamID)
	}
	err := q.Group(bucketExpr).
		Order("date ASC").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// BudgetSpent is the consumer-side interface for current-period spend.
type BudgetSpent interface {
	GetCurrentSpent(ctx context.Context, scope, targetID, period string) float64
}

// PATHealth is the consumer-side interface for circuit snapshots.
type PATHealth interface {
	Snapshot() []provider.ProviderHealthSnapshot
}

// PATReadDeps collects the handler's dependencies.
type PATReadDeps struct {
	KeyLister   PATKeyLister
	UsageSummer UsageSummer
	UsageAgg    usageAggregator
	BudgetSpent BudgetSpent
	Health      PATHealth
	Version     string
}

func NewPATReadHandler(deps PATReadDeps) *PATReadHandler {
	return &PATReadHandler{
		keyLister:   deps.KeyLister,
		usageSummer: deps.UsageSummer,
		agg:         deps.UsageAgg,
		budgetSpent: deps.BudgetSpent,
		health:      deps.Health,
		version:     deps.Version,
	}
}

// GormUsageSummer is the real UsageSummer backed by usage_logs.
type GormUsageSummer struct {
	DB *gorm.DB
}

func (s *GormUsageSummer) TodayByKey(ctx context.Context, keyIDs []int64, costSQL string) (map[int64]UsageAgg, error) {
	result := make(map[int64]UsageAgg, len(keyIDs))
	if len(keyIDs) == 0 {
		return result, nil
	}
	today := localMidnight(time.Now())
	var rows []struct {
		APIKeyID int64
		Req      int64
		Tokens   int64
		Cost     float64
	}
	err := s.DB.WithContext(ctx).
		Table("usage_logs").
		Select("api_key_id, COUNT(*) as req, COALESCE(SUM(input_tokens + output_tokens), 0) as tokens, COALESCE(SUM("+costSQL+"), 0) as cost").
		Where("api_key_id IN ? AND created_at >= ?", keyIDs, today).
		Group("api_key_id").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		result[r.APIKeyID] = UsageAgg{Requests: r.Req, Tokens: r.Tokens, Cost: r.Cost}
	}
	return result, nil
}

// patKeyDTO is the field whitelist for /pat/keys — never serialize model.APIKey.
type patKeyDTO struct {
	ID            int64      `json:"id"`
	Name          string     `json:"name"`
	Status        int16      `json:"status"`
	ExpiresAt     *time.Time `json:"expires_at"`
	TodayRequests int64      `json:"today_requests"`
	TodayTokens   int64      `json:"today_tokens"`
	TodayCost     float64    `json:"today_cost"`
}

// patCallerScope is the PAT caller's tenant scope: wholeOrg is true for the
// platform admin, who is unscoped (orgID 0), and for an org admin inside their
// organization (orgID set), anyone else is limited to their team. An org
// admin with no organization has nothing to scope to and gets nothing here,
// like a member of no team.
// It does not follow applyTeamScope as it is: the PAT middleware used to stamp
// org_id = 0 on every request, which the repository layer reads as "no
// filter", so every PAT saw every tenant's rows (audit #11).
func patCallerScope(c *gin.Context) (orgID, teamID int64, wholeOrg bool) {
	if IsAdmin(c) {
		return 0, 0, true
	}
	orgID, teamID = GetOrgID(c), GetTeamID(c)
	return orgID, teamID, IsOrgAdmin(c) && orgID > 0
}

// visibleKeys lists the keys the caller may see: the whole organization's for
// a whole-org caller, the team's for a team member; a caller without a team
// and without the whole organization has nothing to scope to and gets nothing.
func (h *PATReadHandler) visibleKeys(c *gin.Context) ([]model.APIKey, error) {
	orgID, teamID, wholeOrg := patCallerScope(c)
	switch {
	case wholeOrg:
		return h.keyLister.List(c.Request.Context(), orgID)
	case teamID > 0:
		return h.keyLister.ListByTeam(c.Request.Context(), teamID)
	default:
		return nil, nil
	}
}

func (h *PATReadHandler) Keys(c *gin.Context) {
	keys, err := h.visibleKeys(c)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list keys"})
		return
	}

	keyIDs := make([]int64, len(keys))
	for i, k := range keys {
		keyIDs[i] = k.ID
	}
	agg, err := h.usageSummer.TodayByKey(c.Request.Context(), keyIDs, patCostSQL(c))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to aggregate usage"})
		return
	}

	items := make([]patKeyDTO, 0, len(keys))
	for _, k := range keys {
		a := agg[k.ID]
		items = append(items, patKeyDTO{
			ID:            k.ID,
			Name:          k.Name,
			Status:        k.Status,
			ExpiresAt:     k.ExpiresAt,
			TodayRequests: a.Requests,
			TodayTokens:   a.Tokens,
			TodayCost:     a.Cost,
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

// patDailyDTO is the field whitelist for /pat/usage/summary — time bucket +
// aggregates only, never per-request rows or user content.
type patDailyDTO struct {
	Date     string  `json:"date"`
	Requests int64   `json:"requests"`
	Tokens   int64   `json:"tokens"`
	Cost     float64 `json:"cost"`
}

type patUsageTotalDTO struct {
	Requests int64   `json:"requests"`
	Tokens   int64   `json:"tokens"`
	Cost     float64 `json:"cost"`
}

func (h *PATReadHandler) Usage(c *gin.Context) {
	days := 7
	if d, err := strconv.Atoi(c.Query("days")); err == nil && d > 0 && d <= 90 {
		days = d
	}
	since := localMidnight(time.Now().AddDate(0, 0, -days))

	orgID, teamID, wholeOrg := patCallerScope(c)
	costSQL := patCostSQL(c)
	var rows []DailyAgg
	var err error
	switch {
	case wholeOrg:
		rows, err = h.agg.DailySummary(c.Request.Context(), orgID, costSQL, since)
	case teamID > 0:
		scoped, ok := h.agg.(teamScopedAggregator)
		if !ok {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to aggregate usage"})
			return
		}
		rows, err = scoped.DailySummaryForTeam(c.Request.Context(), orgID, teamID, costSQL, since)
	default:
		// No team to scope to: an unscoped aggregation is the whole instance.
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to aggregate usage"})
		return
	}

	dayItems := make([]patDailyDTO, 0, len(rows))
	var total patUsageTotalDTO
	for _, r := range rows {
		dayItems = append(dayItems, patDailyDTO{Date: r.Date, Requests: r.Requests, Tokens: r.Tokens, Cost: r.Cost})
		total.Requests += r.Requests
		total.Tokens += r.Tokens
		total.Cost += r.Cost
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"days": dayItems, "total": total}})
}

// Budget status thresholds.
const (
	budgetWarnRatio      = 0.8
	budgetScopeKey       = "key"
	budgetStatusExceeded = "exceeded"
	budgetStatusWarning  = "warning"
	budgetStatusOK       = "ok"
)

// patBudgetDTO is the field whitelist for /pat/budgets/status — no key
// internals, no notification config.
type patBudgetDTO struct {
	Name       string  `json:"name"`
	Limit      float64 `json:"limit"`
	Spent      float64 `json:"spent"`
	Percentage float64 `json:"percentage"`
	Status     string  `json:"status"`
}

func (h *PATReadHandler) Budgets(c *gin.Context) {
	keys, err := h.visibleKeys(c)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list keys"})
		return
	}

	items := make([]patBudgetDTO, 0, len(keys))
	for _, k := range keys {
		if k.MaxBudget <= 0 {
			continue // no budget configured — skip
		}
		spent := h.budgetSpent.GetCurrentSpent(c.Request.Context(), budgetScopeKey, strconv.FormatInt(k.ID, 10), k.BudgetPeriod)
		pct := spent / k.MaxBudget * 100
		status := budgetStatusOK
		switch {
		case spent >= k.MaxBudget:
			status = budgetStatusExceeded
		case spent >= k.MaxBudget*budgetWarnRatio:
			status = budgetStatusWarning
		}
		items = append(items, patBudgetDTO{
			Name:       k.Name,
			Limit:      k.MaxBudget,
			Spent:      spent,
			Percentage: pct,
			Status:     status,
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

// patHealthProviderDTO is the field whitelist for /pat/health providers —
// never provider URL, credentials, or secret config.
type patHealthProviderDTO struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Circuit  string `json:"circuit"`
	// AccountID is set for a plan-pool account circuit: Provider is then the
	// pool's provider and the circuit covers that one upstream account.
	AccountID int64 `json:"account_id,omitempty"`
}

func (h *PATReadHandler) Health(c *gin.Context) {
	snaps := h.health.Snapshot()
	providers := make([]patHealthProviderDTO, 0, len(snaps))
	for _, s := range snaps {
		dto := patHealthProviderDTO{
			Provider: s.Provider,
			Model:    s.Model,
			Circuit:  s.State,
		}
		if name, accountID, ok := provider.ParseAccountHealthKey(s.Provider); ok {
			dto.Provider, dto.AccountID = name, accountID
		}
		providers = append(providers, dto)
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"version": h.version, "providers": providers}})
}
