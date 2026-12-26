package admin

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/internal/settings"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type UsageHandler struct {
	db       *gorm.DB
	auditSvc *service.AuditService // set by commercial build; nil in Community
}

func NewUsageHandler(db *gorm.DB, _ string, auditSvc *service.AuditService) *UsageHandler {
	return &UsageHandler{db: db, auditSvc: auditSvc}
}

// applyUsageFilters narrows a usage_logs query from the list endpoints' query
// string. Every column is table-qualified: callers that add a JOIN (teams,
// prompt_templates, api_keys) share column names with usage_logs, and an
// unqualified "created_at" fails as ambiguous in every dialect.
func applyUsageFilters(query *gorm.DB, c *gin.Context) *gorm.DB {
	return applyUsageFiltersSince(query, c, "")
}

// applyUsageFiltersSince is applyUsageFilters with a fallback start date used
// when the request carries none. The fallback is passed in rather than written
// back into the request URL: gin caches c.Query() on first use, so a RawQuery
// rewrite made inside the handler is invisible to the reads below.
func applyUsageFiltersSince(query *gorm.DB, c *gin.Context, defaultStart string) *gorm.DB {
	if m := c.Query("model"); m != "" {
		query = query.Where("usage_logs.model_requested = ?", m)
	}
	if providerID := c.Query("provider_id"); providerID != "" {
		query = query.Where("usage_logs.provider_id = ?", providerID)
	}
	if teamID := c.Query("team_id"); teamID != "" {
		query = query.Where("usage_logs.team_id = ?", teamID)
	}
	if apiKeyID := c.Query("api_key_id"); apiKeyID != "" {
		query = query.Where("usage_logs.api_key_id = ?", apiKeyID)
	}
	if projectID := c.Query("project_id"); projectID != "" {
		query = query.Where("usage_logs.project_id = ?", projectID)
	}
	if applicationID := c.Query("application_id"); applicationID != "" {
		query = query.Where("usage_logs.application_id = ?", applicationID)
	}
	if costCenterID := c.Query("cost_center_id"); costCenterID != "" {
		query = query.Where("usage_logs.cost_center_id = ?", costCenterID)
	}
	// Rows written before the column existed carry no user. They are the work
	// of whoever holds their key now, so the filter stands that holder in
	// rather than leaving history out of every by-person search.
	if userID := c.Query("user_id"); userID != "" {
		query = query.Where("(usage_logs.user_id = ? OR (usage_logs.user_id IS NULL AND usage_logs.api_key_id IN (SELECT id FROM api_keys WHERE created_by_id = ?)))", userID, userID)
	}
	if reqID := strings.TrimSpace(c.Query("request_id")); reqID != "" {
		query = query.Where("usage_logs.request_id = ?", reqID)
	}
	if sessionID := strings.TrimSpace(c.Query("session_id")); sessionID != "" {
		query = query.Where("usage_logs.session_id = ?", sessionID)
	}
	if start := c.Query("start_date"); start != "" {
		if t, err := time.ParseInLocation("2006-01-02", start, statsLoc); err == nil {
			query = query.Where("usage_logs.created_at >= ?", t)
		}
	} else if defaultStart != "" {
		if t, err := time.ParseInLocation("2006-01-02", defaultStart, statsLoc); err == nil {
			query = query.Where("usage_logs.created_at >= ?", t)
		}
	}
	if end := c.Query("end_date"); end != "" {
		if t, err := time.ParseInLocation("2006-01-02", end, statsLoc); err == nil {
			query = query.Where("usage_logs.created_at < ?", t.AddDate(0, 0, 1))
		}
	}
	if hasFallback := c.Query("has_fallback"); hasFallback == "true" {
		query = query.Where("usage_logs.fallback_count > 0")
	}
	// Prompt-cache drill-down (用量页「仅看缓存命中」): same exact-"true" contract
	// as has_fallback. A cache read > 0 means the upstream served part of the
	// prompt from its KV cache; this is unrelated to cache_hit (gateway
	// response cache), which never carries cache tokens.
	if hasCacheRead := c.Query("has_cache_read"); hasCacheRead == "true" {
		query = query.Where("usage_logs.cache_read_tokens > 0")
	}
	// Guardrail-hit drill-down (护栏管理「拦截记录」): both optional and exact-match
	// only — an absent or non-"true" guardrail_triggered narrows nothing, same contract
	// as has_fallback. guardrail_rule is the rule NAME captured at hit time, so rows of
	// a since-renamed or deleted rule stay reachable by their recorded value.
	if triggered := c.Query("guardrail_triggered"); triggered == "true" {
		query = query.Where("usage_logs.guardrail_triggered = ?", true)
	}
	if rule := c.Query("guardrail_rule"); rule != "" {
		query = query.Where("usage_logs.guardrail_rule = ?", rule)
	}
	if status := c.Query("status"); status != "" {
		switch status {
		case "2xx":
			query = query.Where("usage_logs.status_code >= 200 AND usage_logs.status_code < 300")
		case "4xx":
			query = query.Where("usage_logs.status_code >= 400 AND usage_logs.status_code < 500")
		case "5xx":
			query = query.Where("usage_logs.status_code >= 500")
		case "429":
			query = query.Where("usage_logs.status_code = 429")
		case "error":
			// Dashboard health-band drill-down: every failed row, 4xx and 5xx alike.
			query = query.Where("usage_logs.status_code >= 400")
		}
	}
	if rt := c.Query("route_type"); rt != "" {
		query = query.Where("usage_logs.route_type = ?", rt)
	}
	// Optional production-traffic filter (exact "true", same contract as has_fallback).
	if c.Query("exclude_test") == "true" {
		query = excludeSyntheticTraffic(query, "usage_logs.route_type")
	}
	return query
}

// syntheticRouteTypes lists the route_type values of synthetic traffic other than
// the playground: provider connection tests and integrity probes.
var syntheticRouteTypes = []string{"test", "integrity_probe"}

// excludeSyntheticTraffic keeps only production traffic. The playground logs
// under a per-modality type (playground, playground_image, playground_audio, …),
// so its variants are matched by prefix: an exact list silently kept image and
// audio playground requests in "production" statistics.
func excludeSyntheticTraffic(query *gorm.DB, column string) *gorm.DB {
	return query.Where("("+column+" NOT LIKE 'playground%' AND "+column+" NOT IN ?)", syntheticRouteTypes)
}

// applyTeamScope restricts the query to the caller's rows: everyone's for the
// platform admin, the organization's for an org admin, a summary viewer or —
// on a route gated by an aggregate action — a caller who reads aggregates and
// no rows, the team's for a team member, none for a member outside every
// team. The organization is part of it — a query scoped by this alone (the
// fallback and retry statistics) must not hand an org admin the whole instance;
// applyOrgScope repeats the same condition where it is chained after it.
func applyTeamScope(query *gorm.DB, c *gin.Context) *gorm.DB {
	switch {
	case IsAdmin(c):
		return query
	case readsOwnWholeOrg(c):
		if orgID := GetOrgID(c); orgID > 0 {
			return query.Where("org_id = ?", orgID)
		}
	case GetTeamID(c) > 0:
		return query.Where("team_id = ?", GetTeamID(c))
	}
	return query.Where("1 = 0")
}

// applyOrgScope restricts query to the caller's org when org context is set.
func applyOrgScope(query *gorm.DB, c *gin.Context) *gorm.DB {
	orgID := GetOrgID(c)
	if orgID != 0 {
		query = query.Where("org_id = ?", orgID)
	}
	return query
}

// usageListColumns is the explicit column set for list responses. It excludes
// the heavy TEXT content columns (user_message, model_response, up to 64KB
// each); full rows are served by Get. context_snapshot stays: it is a small
// fixed-shape analysis blob consumed by the list's expand row.
var usageListColumns = []string{
	"id", "request_id", "api_key_id", "provider_id", "provider_account_id", "route_type",
	"model_requested", "model_used",
	"input_tokens", "output_tokens", "reasoning_tokens", "cache_read_tokens", "cache_creation_tokens", "cache_creation_1h_tokens",
	"engine_cache_created_tokens",
	"cost", "billable_cost", "currency", "cache_discount",
	"latency_ms", "first_token_ms", "status_code", "error_type",
	"team_id", "org_id", "session_id", "template_id",
	"user_id", "project_id", "application_id", "cost_center_id",
	"fallback_count", "retry_count", "guardrail_triggered", "guardrail_rule",
	// How a stream ended and whether its tokens are estimates (000151): the
	// list's expand row is where a 200 row that is not a whole answer shows.
	"stream_end", "tokens_estimated",
	"plan_overflow", "affinity_hit",
	"cache_hit", "agent_type", "security_events",
	"upstream_request_id", "prompt_hash", "loop_depth",
	"routing_rule_id", "routing_rule_name", "routing_zone",
	// The classifier trace is a small blob of labels (000144), like
	// context_snapshot: it stays, for the list's expand row.
	"classifier_id", "classifier_detail",
	"image_count", "image_size", "image_quality",
	"system_tokens", "history_tokens", "question_tokens", "tool_tokens", "tool_output_tokens",
	"context_window", "context_utilization_bp", "analysis_flags", "context_snapshot",
	"created_at",
}

// Get returns one usage log including the content columns (user_message,
// model_response) that List omits. Team/org scoping matches List: a row the
// caller could not see in the list is reported as 404, not 403.
func (h *UsageHandler) Get(c *gin.Context) {
	id := parseID(c.Param("id"))
	if id <= 0 {
		errorResp(c, http.StatusNotFound, ErrNotFound, "usage log not found")
		return
	}
	query := applyOrgScope(applyTeamScope(h.db.WithContext(c.Request.Context()), c), c)
	var log model.UsageLog
	if err := query.First(&log, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			errorResp(c, http.StatusNotFound, ErrNotFound, "usage log not found")
			return
		}
		internalErr(c, err, "get usage log failed")
		return
	}
	if !IsAdmin(c) {
		maskUpstreamCost(&log)
	}
	names := h.resolveUsageNames(c, []model.UsageLog{log})
	c.JSON(http.StatusOK, gin.H{"data": names.decorate(log)})
}

// usageListRow is a usage row with display names resolved for referenced IDs
// (plan-pool account, API key, team, provider, and the four attribution
// owners). Embedding keeps every UsageLog column at the top level, where
// existing consumers read it. An owner deleted since the row was written keeps
// its name and is flagged, so the list never degrades to a bare id.
type usageListRow struct {
	model.UsageLog
	ProviderAccountName string `json:"provider_account_name,omitempty"`
	APIKeyName          string `json:"api_key_name,omitempty"`
	APIKeyPrefix        string `json:"api_key_prefix,omitempty"`
	TeamName            string `json:"team_name,omitempty"`
	ProviderName        string `json:"provider_name,omitempty"`
	UserName            string `json:"user_name,omitempty"`
	UserDeleted         bool   `json:"user_deleted,omitempty"`
	ProjectName         string `json:"project_name,omitempty"`
	ProjectDeleted      bool   `json:"project_deleted,omitempty"`
	ApplicationName     string `json:"application_name,omitempty"`
	ApplicationDeleted  bool   `json:"application_deleted,omitempty"`
	CostCenterName      string `json:"cost_center_name,omitempty"`
	CostCenterDeleted   bool   `json:"cost_center_deleted,omitempty"`
}

type usageKeyDisplay struct {
	Name   string
	Prefix string
	// Holder of the key now, the stand-in for rows written before user_id.
	CreatedByID *int64
}

// usageEntityName is a display name plus whether its row has since been
// deleted. Usage rows keep pointing at a deleted owner, and the list should
// name it rather than show a bare id.
type usageEntityName struct {
	Name    string
	Deleted bool
}

type usageNameMap map[int64]usageEntityName

func (m usageNameMap) name(id int64) (string, bool) {
	n := m[id]
	return n.Name, n.Deleted
}

type usageResolvedNames struct {
	accounts     map[int64]string
	keys         map[int64]usageKeyDisplay
	teams        map[int64]string
	providers    map[int64]string
	users        usageNameMap
	projects     usageNameMap
	applications usageNameMap
	costCenters  usageNameMap
}

func (n *usageResolvedNames) decorate(log model.UsageLog) usageListRow {
	row := usageListRow{
		UsageLog:            log,
		ProviderAccountName: n.accounts[usageAccountIDOf(&log)],
	}
	if log.APIKeyID != nil {
		if kd, ok := n.keys[*log.APIKeyID]; ok {
			row.APIKeyName = kd.Name
			row.APIKeyPrefix = kd.Prefix
		}
	}
	switch {
	case log.UserID != nil:
		row.UserName, row.UserDeleted = n.users.name(*log.UserID)
	case log.APIKeyID != nil:
		// A row written before user_id existed is shown under the key's
		// current holder, the same stand-in the user_id filter applies.
		if kd, ok := n.keys[*log.APIKeyID]; ok && kd.CreatedByID != nil {
			row.UserName, row.UserDeleted = n.users.name(*kd.CreatedByID)
		}
	}
	if log.ProjectID != nil {
		row.ProjectName, row.ProjectDeleted = n.projects.name(*log.ProjectID)
	}
	if log.ApplicationID != nil {
		row.ApplicationName, row.ApplicationDeleted = n.applications.name(*log.ApplicationID)
	}
	if log.CostCenterID != nil {
		row.CostCenterName, row.CostCenterDeleted = n.costCenters.name(*log.CostCenterID)
	}
	if log.TeamID != nil {
		row.TeamName = n.teams[*log.TeamID]
	}
	if log.ProviderID != nil {
		row.ProviderName = n.providers[*log.ProviderID]
	}
	return row
}

func usageAccountIDOf(log *model.UsageLog) int64 {
	if log == nil || log.ProviderAccountID == nil {
		return 0
	}
	return *log.ProviderAccountID
}

// resolveUsageNames batch-resolves display names for accounts, API keys, teams,
// providers, and the attribution owners referenced by logs. Best-effort:
// missing tables (e.g. partial unit-test schemas) never fail the usage query.
func (h *UsageHandler) resolveUsageNames(c *gin.Context, logs []model.UsageLog) *usageResolvedNames {
	res := &usageResolvedNames{}
	if len(logs) == 0 {
		return res
	}
	ctx := c.Request.Context()

	accountIDs := make([]int64, 0, len(logs))
	keyIDs := make([]int64, 0, len(logs))
	teamIDs := make([]int64, 0, len(logs))
	providerIDs := make([]int64, 0, len(logs))
	projectIDs := make([]int64, 0, len(logs))
	applicationIDs := make([]int64, 0, len(logs))
	costCenterIDs := make([]int64, 0, len(logs))
	seenAccount := map[int64]bool{}
	seenKey := map[int64]bool{}
	seenTeam := map[int64]bool{}
	seenProvider := map[int64]bool{}
	seenUser := map[int64]bool{}
	seenProject := map[int64]bool{}
	seenApplication := map[int64]bool{}
	seenCostCenter := map[int64]bool{}

	var userIDs []int64
	for i := range logs {
		if id := usageAccountIDOf(&logs[i]); id > 0 && !seenAccount[id] {
			seenAccount[id] = true
			accountIDs = append(accountIDs, id)
		}
		if logs[i].APIKeyID != nil && *logs[i].APIKeyID > 0 && !seenKey[*logs[i].APIKeyID] {
			seenKey[*logs[i].APIKeyID] = true
			keyIDs = append(keyIDs, *logs[i].APIKeyID)
		}
		if logs[i].TeamID != nil && *logs[i].TeamID > 0 && !seenTeam[*logs[i].TeamID] {
			seenTeam[*logs[i].TeamID] = true
			teamIDs = append(teamIDs, *logs[i].TeamID)
		}
		if logs[i].ProviderID != nil && *logs[i].ProviderID > 0 && !seenProvider[*logs[i].ProviderID] {
			seenProvider[*logs[i].ProviderID] = true
			providerIDs = append(providerIDs, *logs[i].ProviderID)
		}
		if logs[i].UserID != nil && *logs[i].UserID > 0 && !seenUser[*logs[i].UserID] {
			seenUser[*logs[i].UserID] = true
			userIDs = append(userIDs, *logs[i].UserID)
		}
		if logs[i].ProjectID != nil && *logs[i].ProjectID > 0 && !seenProject[*logs[i].ProjectID] {
			seenProject[*logs[i].ProjectID] = true
			projectIDs = append(projectIDs, *logs[i].ProjectID)
		}
		if logs[i].ApplicationID != nil && *logs[i].ApplicationID > 0 && !seenApplication[*logs[i].ApplicationID] {
			seenApplication[*logs[i].ApplicationID] = true
			applicationIDs = append(applicationIDs, *logs[i].ApplicationID)
		}
		if logs[i].CostCenterID != nil && *logs[i].CostCenterID > 0 && !seenCostCenter[*logs[i].CostCenterID] {
			seenCostCenter[*logs[i].CostCenterID] = true
			costCenterIDs = append(costCenterIDs, *logs[i].CostCenterID)
		}
	}

	if len(accountIDs) > 0 {
		var rows []struct {
			ID   int64
			Name string
		}
		if err := h.db.WithContext(ctx).Table("provider_accounts").
			Select("id, name").Where("id IN ?", accountIDs).Find(&rows).Error; err == nil {
			res.accounts = make(map[int64]string, len(rows))
			for _, r := range rows {
				res.accounts[r.ID] = r.Name
			}
		}
	}
	if len(keyIDs) > 0 {
		var rows []struct {
			ID          int64
			Name        string
			KeyPrefix   string
			CreatedByID *int64
		}
		if err := h.db.WithContext(ctx).Table("api_keys").
			Select("id, name, key_prefix, created_by_id").Where("id IN ?", keyIDs).Find(&rows).Error; err == nil {
			res.keys = make(map[int64]usageKeyDisplay, len(rows))
			for _, r := range rows {
				res.keys[r.ID] = usageKeyDisplay{Name: r.Name, Prefix: r.KeyPrefix, CreatedByID: r.CreatedByID}
			}
		}
		// Rows without a user of their own take the key's current holder, so
		// that holder's name is needed too.
		for i := range logs {
			if logs[i].UserID != nil || logs[i].APIKeyID == nil {
				continue
			}
			if kd, ok := res.keys[*logs[i].APIKeyID]; ok && kd.CreatedByID != nil && !seenUser[*kd.CreatedByID] {
				seenUser[*kd.CreatedByID] = true
				userIDs = append(userIDs, *kd.CreatedByID)
			}
		}
	}
	if len(teamIDs) > 0 {
		var rows []struct {
			ID          int64
			Name        string
			DisplayName string
		}
		if err := h.db.WithContext(ctx).Table("teams").
			Select("id, name, display_name").Where("id IN ?", teamIDs).Find(&rows).Error; err == nil {
			res.teams = make(map[int64]string, len(rows))
			for _, r := range rows {
				if r.DisplayName != "" {
					res.teams[r.ID] = r.DisplayName
				} else {
					res.teams[r.ID] = r.Name
				}
			}
		}
	}
	if len(providerIDs) > 0 {
		var rows []struct {
			ID          int64
			Name        string
			DisplayName string
		}
		if err := h.db.WithContext(ctx).Table("providers").
			Select("id, name, display_name").Where("id IN ?", providerIDs).Find(&rows).Error; err == nil {
			res.providers = make(map[int64]string, len(rows))
			for _, r := range rows {
				if r.DisplayName != "" {
					res.providers[r.ID] = r.DisplayName
				} else {
					res.providers[r.ID] = r.Name
				}
			}
		}
	}
	res.users = usageEntityNames(h.db.WithContext(ctx), "users", "COALESCE(NULLIF(display_name, ''), username)", userIDs)
	res.projects = usageEntityNames(h.db.WithContext(ctx), "projects", "name", projectIDs)
	res.applications = usageEntityNames(h.db.WithContext(ctx), "applications", "name", applicationIDs)
	res.costCenters = usageEntityNames(h.db.WithContext(ctx), "cost_centers", "name", costCenterIDs)
	return res
}

// usageEntityNames resolves the ids of one attribution owner's table to
// display names, deleted rows included. nameExpr is a column expression chosen
// by the caller, never request input. Best effort for the list: a failed
// lookup leaves the names off the rows.
func usageEntityNames(db *gorm.DB, table, nameExpr string, ids []int64) usageNameMap {
	names, _ := lookupUsageEntityNames(db, table, nameExpr, ids)
	return names
}

// lookupUsageEntityNames is usageEntityNames with its error, for a caller that
// must not hand out rows whose owners silently failed to resolve.
// Deletion is read as a plain boolean: a gorm.DeletedAt destination would make
// the lookup soft-delete aware and hide exactly the rows this exists to name.
func lookupUsageEntityNames(db *gorm.DB, table, nameExpr string, ids []int64) (usageNameMap, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var rows []struct {
		ID      int64
		Name    string
		Deleted bool
	}
	if err := db.Table(table).
		Select("id, "+nameExpr+" AS name, deleted_at IS NOT NULL AS deleted").Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	names := make(usageNameMap, len(rows))
	for _, r := range rows {
		names[r.ID] = usageEntityName{Name: r.Name, Deleted: r.Deleted}
	}
	return names, nil
}

// defaultUsageWindowStart returns the fallback 30-day calendar start date in
// statsLoc for List, Stats, and ExportCSV when no explicit start_date is given.
// An exact request_id or session_id lookup is indexed and selective on its own,
// so it bypasses the default window and can find rows however old.
func defaultUsageWindowStart(c *gin.Context) string {
	if c.Query("start_date") != "" || strings.TrimSpace(c.Query("request_id")) != "" || strings.TrimSpace(c.Query("session_id")) != "" {
		return ""
	}
	return time.Now().In(statsLoc).AddDate(0, 0, -30).Format("2006-01-02")
}

// maskUpstreamCost hides platform upstream procurement cost and upstream-basis
// cache discount from every caller but the platform admin — team members and
// org admins alike — by presenting the customer-billable basis consistently.
func maskUpstreamCost(log *model.UsageLog) {
	if log == nil {
		return
	}
	if log.BillableCost > 0 {
		log.Cost = log.BillableCost
	} else {
		log.BillableCost = log.Cost
	}
	log.CacheDiscount = nil
}

func (h *UsageHandler) List(c *gin.Context) {
	// U-04: an unbounded COUNT on a multi-hundred-million-row retention table
	// pinned a pool connection for tens of seconds on every panel refresh.
	// Give List the same default 30-day window as Stats — set once here so
	// BOTH the list query and the COUNT below see identical filters.
	// An exact request/session id is selective on its own (indexed), and the
	// lookup it serves must find its row however old: no default window then.
	// The window is handed to the filters as a value, not written into the URL:
	// gin caches c.Query() on first use, so a RawQuery rewrite here was never
	// seen by applyUsageFilters and the default did not take effect.
	defaultStart := defaultUsageWindowStart(c)
	// Secondary sort key (id DESC) keeps offset pagination deterministic when
	// multiple rows share the exact same created_at timestamp.
	query := applyOrgScope(applyTeamScope(applyUsageFiltersSince(h.db.WithContext(c.Request.Context()).Order("usage_logs.created_at DESC, usage_logs.id DESC"), c, defaultStart), c), c)

	var total int64
	applyOrgScope(applyTeamScope(applyUsageFiltersSince(h.db.WithContext(c.Request.Context()).Model(&model.UsageLog{}), c, defaultStart), c), c).Count(&total)

	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	offset := (page - 1) * pageSize

	var logs []model.UsageLog
	if err := query.Select(usageListColumns).Offset(offset).Limit(pageSize).Find(&logs).Error; err != nil {
		internalErr(c, err, "list usage failed")
		return
	}
	var rows []usageListRow
	if logs != nil {
		names := h.resolveUsageNames(c, logs)
		rows = make([]usageListRow, len(logs))
		for i := range logs {
			if !IsAdmin(c) {
				maskUpstreamCost(&logs[i])
			}
			rows[i] = names.decorate(logs[i])
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"data": rows,
		"pagination": gin.H{
			"total":     total,
			"page":      page,
			"page_size": pageSize,
		},
	})
}

// Cache discount aggregates, split by the cache that produced them. A
// response-cache HIT row (cache_hit = TRUE) never carries prompt-cache
// tokens, and a row priced for prompt-cache tokens is never a HIT, so the
// flag separates the two cleanly. cache_discount / cache_discount_rows are
// prompt-cache only (the usage page's prompt-cache card reads them); the
// cache_hit_* aggregates are the response cache's share — what the mapping's
// HIT multiplier took off. TRUE/FALSE literals compare the boolean column
// alike on PostgreSQL and SQLite.
const (
	cacheDiscountSumSQL     = "COALESCE(SUM(CASE WHEN cache_hit = FALSE THEN cache_discount END), 0)"
	cacheDiscountRowsSQL    = "COUNT(CASE WHEN cache_hit = FALSE THEN cache_discount END)"
	cacheHitRequestsSQL     = "COUNT(CASE WHEN cache_hit = TRUE THEN 1 END)"
	cacheHitDiscountSumSQL  = "COALESCE(SUM(CASE WHEN cache_hit = TRUE THEN cache_discount END), 0)"
	cacheHitDiscountRowsSQL = "COUNT(CASE WHEN cache_hit = TRUE THEN cache_discount END)"
	usageBillableSQL        = "CASE WHEN billable_cost > 0 THEN billable_cost ELSE cost END"
	usageBillableAliasSQL   = "CASE WHEN u.billable_cost > 0 THEN u.billable_cost ELSE u.cost END"
)

type usageStats struct {
	TotalRequests       int64 `json:"total_requests"`
	TotalSessions       int64 `json:"total_sessions"`
	TotalTokens         int64 `json:"total_tokens"`
	InputTokens         int64 `json:"input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	ReasoningTokens     int64 `json:"reasoning_tokens"`
	CacheReadTokens     int64 `json:"cache_read_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_tokens"`
	// PromptCacheInputTokens sums input_tokens of rows that actually reached an
	// upstream (cache_hit = FALSE): the true denominator for prompt-cache hit
	// rate so gateway response-cache HIT rows never dilute it.
	PromptCacheInputTokens int64 `json:"prompt_cache_input_tokens"`
	// CacheRequests counts requests with cache_read_tokens > 0 (prompt-cache
	// hits). CacheDiscount sums usage_logs.cache_discount of those rows only
	// (signed, cost basis — response-cache HITs are counted separately below);
	// CacheDiscountRows counts the rows that recorded one, so a client can tell
	// "no discount" (rows > 0, sum 0) from "nothing recorded yet" (rows == 0,
	// e.g. a window of rows written before the column existed).
	CacheRequests     int64   `json:"cache_requests"`
	CacheDiscount     float64 `json:"cache_discount"`
	CacheDiscountRows int64   `json:"cache_discount_rows"`
	// Response-cache share: CacheHitRequests counts gateway HIT rows
	// (cache_hit = true); CacheHitDiscount / CacheHitDiscountRows are the
	// discount the mapping's HIT multiplier gave them, same rows-vs-sum
	// contract as above.
	CacheHitRequests       int64   `json:"cache_hit_requests"`
	CacheHitDiscount       float64 `json:"cache_hit_discount"`
	CacheHitDiscountRows   int64   `json:"cache_hit_discount_rows"`
	TotalCost              float64 `json:"total_cost"`
	TotalBillableCost      float64 `json:"total_billable_cost"`
	CostPer1kTokens        float64 `json:"cost_per_1k_tokens"`
	CostPerRequest         float64 `json:"cost_per_request"`
	BillableCostPer1k      float64 `json:"billable_cost_per_1k_tokens"`
	BillableCostPerRequest float64 `json:"billable_cost_per_request"`
	AvgLatencyMs           float64 `json:"avg_latency_ms"`
	AvgFirstTokenMs        float64 `json:"avg_first_token_ms"`
	ErrorRate              float64 `json:"error_rate"`
	ActiveAPIKeys          int64   `json:"active_api_keys"`
	TotalImages            int64   `json:"total_images"`
	FallbackRate           float64 `json:"fallback_rate"`
	RetryRate              float64 `json:"retry_rate"`
	GuardrailRate          float64 `json:"guardrail_block_rate"`
	Currency               string  `json:"currency"`
}

func (h *UsageHandler) Stats(c *gin.Context) {
	// U-09 fix: a query FACTORY, not a shared chain. GORM clause state
	// (Group/Order/Limit/Select) persists on a reused *gorm.DB — the old
	// single `base` chain leaked the currency probe's GROUP BY currency /
	// ORDER BY SUM(cost) DESC / LIMIT 1 into every later aggregation, so
	// mixed-currency deployments got stats for ONLY the top currency (and
	// the per-currency breakdown itself was truncated to one row by the
	// leftover LIMIT). Session{NewDB:true} is NOT used deliberately: it
	// would also drop the Model, tenant scoping, time filters and request
	// context bound here. Each consumer builds a fresh query.
	defaultStart := defaultUsageWindowStart(c)
	newQuery := func() *gorm.DB {
		return applyOrgScope(applyTeamScope(applyUsageFiltersSince(h.db.WithContext(c.Request.Context()).Model(&model.UsageLog{}), c, defaultStart), c), c)
	}

	// Determine primary currency (independent query — pollutes nothing).
	// Single-currency design: the deployment's billing_currency is fixed at
	// first install and every usage row carries it, so no detection query is
	// needed — read the platform currency directly.
	primaryCurrency := settings.PlatformCurrency()
	var stats usageStats
	// Aggregate scans are checked: a failed query must surface as an error, not
	// as a zeroed report that looks like "no traffic".
	if err := newQuery().Select(
		"COUNT(*) as total_requests, " +
			"COUNT(DISTINCT CASE WHEN session_id != '' THEN session_id END) as total_sessions, " +
			"COALESCE(SUM(input_tokens + output_tokens), 0) as total_tokens, " +
			"COALESCE(SUM(input_tokens), 0) as input_tokens, " +
			"COALESCE(SUM(output_tokens), 0) as output_tokens, " +
			"COALESCE(SUM(reasoning_tokens), 0) as reasoning_tokens, " +
			"COALESCE(SUM(cache_read_tokens), 0) as cache_read_tokens, COALESCE(SUM(cache_creation_tokens), 0) as cache_creation_tokens, " +
			"COALESCE(SUM(CASE WHEN cache_hit = FALSE THEN input_tokens END), 0) as prompt_cache_input_tokens, " +
			"COUNT(CASE WHEN cache_read_tokens > 0 THEN 1 END) as cache_requests, " +
			cacheDiscountSumSQL + " as cache_discount, " + cacheDiscountRowsSQL + " as cache_discount_rows, " +
			cacheHitRequestsSQL + " as cache_hit_requests, " + cacheHitDiscountSumSQL + " as cache_hit_discount, " + cacheHitDiscountRowsSQL + " as cache_hit_discount_rows, " +
			"COALESCE(AVG(latency_ms), 0) as avg_latency_ms, " +
			"COALESCE(AVG(CASE WHEN first_token_ms IS NOT NULL THEN first_token_ms END), 0) as avg_first_token_ms, " +
			"COUNT(DISTINCT api_key_id) as active_api_keys, " +
			"COALESCE(SUM(CASE WHEN status_code = 200 THEN image_count END), 0) as total_images",
	).Scan(&stats).Error; err != nil {
		internalErr(c, err, "usage stats failed")
		return
	}

	// Error/fallback/retry/guardrail counts (independent query)
	var rates struct {
		ErrorCount     int64
		FallbackCount  int64
		RetryCount     int64
		GuardrailCount int64
	}
	if err := newQuery().Select(
		"COUNT(CASE WHEN status_code >= 400 THEN 1 END) as error_count, " +
			"COUNT(CASE WHEN fallback_count > 0 THEN 1 END) as fallback_count, " +
			"COUNT(CASE WHEN retry_count > 0 THEN 1 END) as retry_count, " +
			"COUNT(CASE WHEN guardrail_triggered THEN 1 END) as guardrail_count",
	).Scan(&rates).Error; err != nil {
		internalErr(c, err, "usage stats failed")
		return
	}

	// Cost (independent query) — single currency, no filtering needed.
	// Admins receive both upstream procurement cost (total_cost) and customer-
	// billable spend (total_billable_cost); non-admin team callers receive the
	// billable basis on both fields so upstream pricing/markup is never leaked.
	var costResult struct {
		Total         float64
		TotalBillable float64
	}
	if err := newQuery().
		Select("COALESCE(SUM(cost), 0) as total, COALESCE(SUM(" + usageBillableSQL + "), 0) as total_billable").
		Scan(&costResult).Error; err != nil {
		internalErr(c, err, "usage stats failed")
		return
	}
	isAdmin := IsAdmin(c)
	stats.TotalBillableCost = costResult.TotalBillable
	if isAdmin {
		stats.TotalCost = costResult.Total
	} else {
		stats.TotalCost = costResult.TotalBillable
		// Cache discounts are calculated on the upstream cost basis (list price − upstream cost);
		// clear them for non-admin callers so upstream pricing/markup is never leaked.
		stats.CacheDiscount = 0
		stats.CacheDiscountRows = 0
		stats.CacheHitDiscount = 0
		stats.CacheHitDiscountRows = 0
	}
	stats.Currency = primaryCurrency

	// Derived metrics with zero-division guards
	if stats.TotalTokens > 0 {
		stats.CostPer1kTokens = stats.TotalCost / float64(stats.TotalTokens) * 1000
		stats.BillableCostPer1k = stats.TotalBillableCost / float64(stats.TotalTokens) * 1000
	}
	if stats.TotalRequests > 0 {
		stats.CostPerRequest = stats.TotalCost / float64(stats.TotalRequests)
		stats.BillableCostPerRequest = stats.TotalBillableCost / float64(stats.TotalRequests)
		stats.ErrorRate = float64(rates.ErrorCount) / float64(stats.TotalRequests)
		stats.FallbackRate = float64(rates.FallbackCount) / float64(stats.TotalRequests)
		stats.RetryRate = float64(rates.RetryCount) / float64(stats.TotalRequests)
		stats.GuardrailRate = float64(rates.GuardrailCount) / float64(stats.TotalRequests)
	}

	costBasis := "billable"
	if isAdmin {
		costBasis = "dual"
	}

	// Per-currency breakdown removed (single-currency design): every row is
	// the deployment currency; "currency" above carries it for display.

	data := gin.H{
		"total_requests":              stats.TotalRequests,
		"total_sessions":              stats.TotalSessions,
		"total_tokens":                stats.TotalTokens,
		"input_tokens":                stats.InputTokens,
		"output_tokens":               stats.OutputTokens,
		"reasoning_tokens":            stats.ReasoningTokens,
		"cache_read_tokens":           stats.CacheReadTokens,
		"cache_creation_tokens":       stats.CacheCreationTokens,
		"prompt_cache_input_tokens":   stats.PromptCacheInputTokens,
		"cache_requests":              stats.CacheRequests,
		"cache_discount":              stats.CacheDiscount,
		"cache_discount_rows":         stats.CacheDiscountRows,
		"cache_hit_requests":          stats.CacheHitRequests,
		"cache_hit_discount":          stats.CacheHitDiscount,
		"cache_hit_discount_rows":     stats.CacheHitDiscountRows,
		"total_cost":                  stats.TotalCost,
		"total_billable_cost":         stats.TotalBillableCost,
		"cost_per_1k_tokens":          stats.CostPer1kTokens,
		"cost_per_request":            stats.CostPerRequest,
		"billable_cost_per_1k_tokens": stats.BillableCostPer1k,
		"billable_cost_per_request":   stats.BillableCostPerRequest,
		"cost_basis":                  costBasis,
		"avg_latency_ms":              stats.AvgLatencyMs,
		"avg_first_token_ms":          stats.AvgFirstTokenMs,
		"error_rate":                  stats.ErrorRate,
		"active_api_keys":             stats.ActiveAPIKeys,
		"total_images":                stats.TotalImages,
		"fallback_rate":               stats.FallbackRate,
		"retry_rate":                  stats.RetryRate,
		"guardrail_block_rate":        stats.GuardrailRate,
		"currency":                    stats.Currency,
	}

	// Global-view-only resource totals. These are point-in-time counts of
	// organizations / members / API keys, only meaningful when no org scope
	// is selected (org_id == 0). Count queries respect soft-delete via GORM.
	if GetOrgID(c) == 0 {
		var orgCount, memberCount, totalKeys int64
		h.db.Model(&model.Organization{}).Count(&orgCount)
		h.db.Model(&model.User{}).Count(&memberCount)
		h.db.Model(&model.APIKey{}).Count(&totalKeys)
		data["organization_count"] = orgCount
		data["member_count"] = memberCount
		data["total_api_keys"] = totalKeys
	}

	c.JSON(http.StatusOK, gin.H{"data": data})
}

type DailyStat struct {
	Date                string `json:"date"`
	Count               int64  `json:"count"`
	Tokens              int64  `json:"tokens"`
	InputTokens         int64  `json:"input_tokens"`
	OutputTokens        int64  `json:"output_tokens"`
	ReasoningTokens     int64  `json:"reasoning_tokens"`
	CacheReadTokens     int64  `json:"cache_read_tokens"`
	CacheCreationTokens int64  `json:"cache_creation_tokens"`
	// CacheRequests / CacheDiscount: per-day counterparts of usageStats (see there)
	CacheRequests       int64   `json:"cache_requests"`
	CacheDiscount       float64 `json:"cache_discount"`
	FallbackCountDaily  int64   `json:"fallback_count_daily"`
	RetryCountDaily     int64   `json:"retry_count_daily"`
	GuardrailCountDaily int64   `json:"guardrail_count_daily"`
	ErrorCountDaily     int64   `json:"error_count_daily"`
	Cost                float64 `json:"cost"`
	BillableCost        float64 `json:"billable_cost"`
}

func (h *UsageHandler) DailyTrend(c *gin.Context) {
	days := 7
	if d, err := strconv.Atoi(c.Query("days")); err == nil && d > 0 {
		// U-04: clamp the trend window — days=36500 was accepted and scanned
		// the whole retention.
		if d > 90 {
			d = 90
		}
		days = d
	}
	var results []DailyStat

	// Single-currency design: every row is the deployment currency, so daily
	// costs are directly comparable without detection or filtering.
	primaryCurrency := settings.PlatformCurrency()
	isAdmin := IsAdmin(c)

	bucketExpr := dayBucketExpr(h.db.Dialector.Name(), "created_at")
	dataQuery := applyOrgScope(applyTeamScope(applyUsageFilters(h.db.WithContext(c.Request.Context()).
		Model(&model.UsageLog{}), c), c), c).
		Select(bucketExpr+" as date, COUNT(*) as count, COALESCE(SUM(input_tokens + output_tokens), 0) as tokens, COALESCE(SUM(input_tokens), 0) as input_tokens, COALESCE(SUM(output_tokens), 0) as output_tokens, COALESCE(SUM(reasoning_tokens), 0) as reasoning_tokens, COALESCE(SUM(cache_read_tokens), 0) as cache_read_tokens, COALESCE(SUM(cache_creation_tokens), 0) as cache_creation_tokens, COUNT(CASE WHEN cache_read_tokens > 0 THEN 1 END) as cache_requests, "+cacheDiscountSumSQL+" as cache_discount, COUNT(CASE WHEN fallback_count > 0 THEN 1 END) as fallback_count_daily, COUNT(CASE WHEN retry_count > 0 THEN 1 END) as retry_count_daily, COUNT(CASE WHEN guardrail_triggered THEN 1 END) as guardrail_count_daily, COUNT(CASE WHEN status_code >= 400 THEN 1 END) as error_count_daily, COALESCE(SUM(cost), 0) as cost, COALESCE(SUM("+usageBillableSQL+"), 0) as billable_cost").
		Where("created_at >= ?", localMidnight(time.Now().AddDate(0, 0, -days))).
		Group(bucketExpr).
		Order("date ASC")
	rows, err := dataQuery.Rows()
	if err != nil {
		internalErr(c, err, "daily trend query failed")
		return
	}
	defer rows.Close()

	for rows.Next() {
		var s DailyStat
		if err := rows.Scan(&s.Date, &s.Count, &s.Tokens, &s.InputTokens, &s.OutputTokens, &s.ReasoningTokens, &s.CacheReadTokens, &s.CacheCreationTokens, &s.CacheRequests, &s.CacheDiscount, &s.FallbackCountDaily, &s.RetryCountDaily, &s.GuardrailCountDaily, &s.ErrorCountDaily, &s.Cost, &s.BillableCost); err != nil {
			continue
		}
		if !isAdmin {
			s.Cost = s.BillableCost
			s.CacheDiscount = 0
		}
		results = append(results, s)
	}

	if results == nil {
		results = []DailyStat{}
	}
	c.JSON(http.StatusOK, gin.H{"data": results, "currency": primaryCurrency})
}

type ModelDist struct {
	Model        string  `json:"model"`
	Count        int64   `json:"count"`
	Tokens       int64   `json:"tokens"`
	Cost         float64 `json:"cost"`
	BillableCost float64 `json:"billable_cost"`
	ImageCount   *int64  `json:"image_count"`
	// Prompt-cache breakdown (input is the denominator of the hit rate; the
	// cache fields mirror usageStats). 0 on deployments without cache traffic.
	InputTokens         int64   `json:"input_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens"`
	CacheRequests       int64   `json:"cache_requests"`
	CacheDiscount       float64 `json:"cache_discount"`
}

type TemplateStat struct {
	TemplateID        int64   `json:"template_id"`
	TemplateName      string  `json:"template_name"`
	TotalRequests     int64   `json:"total_requests"`
	TotalTokens       int64   `json:"total_tokens"`
	TotalCost         float64 `json:"total_cost"`
	TotalBillableCost float64 `json:"total_billable_cost"`
}

// localMidnight truncates to midnight in the statistics timezone
// (see stats_timezone.go). time.Truncate(24h) would align to UTC midnight
// and skew day buckets on non-UTC servers.
func localMidnight(t time.Time) time.Time {
	t = t.In(statsLoc)
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, statsLoc)
}

// detectPrimaryCurrency removed (single-currency design): the deployment's
// billing_currency is fixed at first install; use settings.PlatformCurrency().

// TemplateStats aggregates usage by prompt template (template_id), joining
// prompt_templates for display names. Only requests that used a template
// (template_id IS NOT NULL) are counted. Returns [] when no template usage.
func (h *UsageHandler) TemplateStats(c *gin.Context) {
	days := 7
	if d, err := strconv.Atoi(c.Query("days")); err == nil && d > 0 {
		days = d
	}

	// Filters and tenant scope run on usage_logs ALONE, as a subquery:
	// prompt_templates shares created_at and org_id with usage_logs, so on the
	// joined query both the date filters and applyOrgScope were ambiguous for
	// every tenant-scoped caller, and the unchecked Scan served "[]" as if no
	// template had traffic (same failure as TeamStats).
	windowed := applyOrgScope(applyTeamScope(applyUsageFilters(h.db.WithContext(c.Request.Context()).
		Model(&model.UsageLog{}), c), c), c).
		Select("template_id", "input_tokens", "output_tokens", "cost", "billable_cost").
		Where("template_id IS NOT NULL AND created_at >= ?", time.Now().AddDate(0, 0, -days))

	var results []TemplateStat
	if err := h.db.WithContext(c.Request.Context()).
		Table("(?) AS u", windowed).
		Select("u.template_id AS template_id, COALESCE(prompt_templates.name, '') AS template_name, COUNT(*) AS total_requests, " +
			"COALESCE(SUM(u.input_tokens + u.output_tokens), 0) AS total_tokens, COALESCE(SUM(u.cost), 0) AS total_cost, " +
			"COALESCE(SUM(" + usageBillableAliasSQL + "), 0) AS total_billable_cost").
		Joins("LEFT JOIN prompt_templates ON prompt_templates.id = u.template_id").
		Group("u.template_id, prompt_templates.name").
		Order("total_requests DESC").
		Limit(20).
		Scan(&results).Error; err != nil {
		internalErr(c, err, "template stats failed")
		return
	}

	if !IsAdmin(c) {
		for i := range results {
			results[i].TotalCost = results[i].TotalBillableCost
		}
	}
	if results == nil {
		results = []TemplateStat{}
	}
	c.JSON(http.StatusOK, gin.H{"data": results})
}

func (h *UsageHandler) ModelDistribution(c *gin.Context) {
	days := 7
	if d, err := strconv.Atoi(c.Query("days")); err == nil && d > 0 {
		days = d
	}
	limit := 10
	if l, err := strconv.Atoi(c.Query("limit")); err == nil && l > 0 {
		if l > 100 {
			l = 100
		}
		limit = l
	}
	page := 1
	if p, err := strconv.Atoi(c.Query("page")); err == nil && p > 0 {
		page = p
	}
	offset := (page - 1) * limit
	since := time.Now().AddDate(0, 0, -days)

	base := func() *gorm.DB {
		return applyOrgScope(applyTeamScope(applyUsageFilters(h.db.WithContext(c.Request.Context()).
			Model(&model.UsageLog{}), c), c), c).
			Where("model_requested <> ? AND model_requested <> ''", service.UsageNoModel).
			Where("created_at >= ?", since)
	}

	var total int64
	if err := base().Distinct("model_requested").Count(&total).Error; err != nil {
		internalErr(c, err, "model distribution count failed")
		return
	}

	var results []ModelDist
	// A request rejected before a model was known (sentinel "-") or an internal
	// probe row with no model name ("") is not a real model: keep it in totals
	// and logs, and out of this per-model ranking.
	if err := base().
		Select("model_requested as model, COUNT(*) as count, COALESCE(SUM(input_tokens + output_tokens), 0) as tokens, COALESCE(SUM(cost), 0) as cost, COALESCE(SUM(" + usageBillableSQL + "), 0) as billable_cost, COALESCE(SUM(CASE WHEN status_code = 200 THEN image_count END), 0) as image_count, " +
			"COALESCE(SUM(input_tokens), 0) as input_tokens, COALESCE(SUM(cache_read_tokens), 0) as cache_read_tokens, COALESCE(SUM(cache_creation_tokens), 0) as cache_creation_tokens, COUNT(CASE WHEN cache_read_tokens > 0 THEN 1 END) as cache_requests, " + cacheDiscountSumSQL + " as cache_discount").
		Group("model_requested").
		Order("count DESC, model_requested ASC").
		Offset(offset).
		Limit(limit).
		Scan(&results).Error; err != nil {
		internalErr(c, err, "model distribution failed")
		return
	}

	if !IsAdmin(c) {
		for i := range results {
			results[i].Cost = results[i].BillableCost
			results[i].CacheDiscount = 0
		}
	}
	if results == nil {
		results = []ModelDist{}
	}
	c.JSON(http.StatusOK, gin.H{
		"data": results,
		"pagination": gin.H{
			"total":     total,
			"page":      page,
			"page_size": limit,
		},
	})
}

type TeamStat struct {
	TeamID            int     `json:"team_id"`
	TeamName          string  `json:"team_name"`
	TotalRequests     int64   `json:"total_requests"`
	TotalTokens       int64   `json:"total_tokens"`
	TotalCost         float64 `json:"total_cost"`
	TotalBillableCost float64 `json:"total_billable_cost"`
	// Prompt-cache breakdown, same shape as ModelDist
	InputTokens         int64   `json:"input_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens"`
	CacheRequests       int64   `json:"cache_requests"`
	CacheDiscount       float64 `json:"cache_discount"`
}

func (h *UsageHandler) TeamStats(c *gin.Context) {
	days := 7 // same default window as the other usage endpoints
	if d, err := strconv.Atoi(c.Query("days")); err == nil && d > 0 {
		days = d
	}
	limit := 10
	if l, err := strconv.Atoi(c.Query("limit")); err == nil && l > 0 {
		if l > 100 {
			l = 100
		}
		limit = l
	}
	page := 1
	if p, err := strconv.Atoi(c.Query("page")); err == nil && p > 0 {
		page = p
	}
	offset := (page - 1) * limit

	// Single-currency design: no detection, no row filtering.
	primaryCurrency := settings.PlatformCurrency()

	// Filters run on usage_logs ALONE, as a subquery. applyTeamScope /
	// applyOrgScope emit UNQUALIFIED column names, and the teams join shares
	// org_id with usage_logs.
	since := time.Now().AddDate(0, 0, -days)
	buildWindowed := func() *gorm.DB {
		w := applyOrgScope(applyTeamScope(applyUsageFilters(h.db.WithContext(c.Request.Context()).
			Model(&model.UsageLog{}), c), c), c).
			Select("team_id", "input_tokens", "output_tokens", "cost", "billable_cost", "cache_read_tokens", "cache_creation_tokens", "cache_discount", "cache_hit")
		if days > 0 {
			w = w.Where("created_at >= ?", since)
		}
		return w
	}

	var total int64
	if err := h.db.WithContext(c.Request.Context()).
		Table("(?) AS u", buildWindowed()).
		Select("COUNT(DISTINCT COALESCE(u.team_id, 0))").
		Scan(&total).Error; err != nil {
		internalErr(c, err, "team stats count failed")
		return
	}

	var results []TeamStat
	if err := h.db.WithContext(c.Request.Context()).
		Table("(?) AS u", buildWindowed()).
		// Ungrouped rows (team_id NULL → 0) carry an empty team_name; the
		// client localizes them as the default group ("默认分组") — a known
		// bucket of users outside any team, not missing data ("Unknown").
		Select("COALESCE(u.team_id, 0) AS team_id, COALESCE(teams.display_name, '') AS team_name, COUNT(*) AS total_requests, " +
			"COALESCE(SUM(u.input_tokens + u.output_tokens), 0) AS total_tokens, COALESCE(SUM(u.cost), 0) AS total_cost, " +
			"COALESCE(SUM(" + usageBillableAliasSQL + "), 0) AS total_billable_cost, " +
			"COALESCE(SUM(u.input_tokens), 0) AS input_tokens, COALESCE(SUM(u.cache_read_tokens), 0) AS cache_read_tokens, " +
			"COALESCE(SUM(u.cache_creation_tokens), 0) AS cache_creation_tokens, COUNT(CASE WHEN u.cache_read_tokens > 0 THEN 1 END) AS cache_requests, COALESCE(SUM(CASE WHEN u.cache_hit = FALSE THEN u.cache_discount END), 0) AS cache_discount").
		Joins("LEFT JOIN teams ON teams.id = u.team_id").
		Group("u.team_id, teams.display_name").
		Order("total_billable_cost DESC, COALESCE(u.team_id, 0) ASC").
		Offset(offset).
		Limit(limit).
		Scan(&results).Error; err != nil {
		internalErr(c, err, "team stats failed")
		return
	}

	if !IsAdmin(c) {
		for i := range results {
			results[i].TotalCost = results[i].TotalBillableCost
			results[i].CacheDiscount = 0
		}
	}
	if results == nil {
		results = []TeamStat{}
	}
	c.JSON(http.StatusOK, gin.H{
		"data":     results,
		"currency": primaryCurrency,
		"pagination": gin.H{
			"total":     total,
			"page":      page,
			"page_size": limit,
		},
	})
}

// attributionDim describes one grouping of the attribution summary: the
// usage_logs column, the table that owns its ids, and the expression naming a
// row of that table. nameExpr is chosen here, never request input.
type attributionDim struct {
	col      string
	table    string
	nameExpr string
}

var attributionDims = map[string]attributionDim{
	"project":     {col: "project_id", table: "projects", nameExpr: "name"},
	"application": {col: "application_id", table: "applications", nameExpr: "name"},
	"cost_center": {col: "cost_center_id", table: "cost_centers", nameExpr: "name"},
	"user":        {col: "user_id", table: "users", nameExpr: "COALESCE(NULLIF(display_name, ''), username)"},
}

// AttributionStat is one row of the attribution summary. ID 0 is the unassigned
// bucket (requests that carry no value for the dimension); its Name is empty.
type AttributionStat struct {
	ID                  int64   `json:"id"`
	Name                string  `json:"name"`
	Deleted             bool    `json:"deleted"`
	TotalRequests       int64   `json:"total_requests"`
	TotalTokens         int64   `json:"total_tokens"`
	TotalCost           float64 `json:"total_cost"`
	TotalBillableCost   float64 `json:"total_billable_cost"`
	InputTokens         int64   `json:"input_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens"`
	CacheRequests       int64   `json:"cache_requests"`
	CacheDiscount       float64 `json:"cache_discount"`
}

// Attribution summarizes requests, tokens and cost by one attribution owner —
// project, application, cost center or person — over the list filters, in the
// shape of TeamStats. Drilling down to models needs no second endpoint: the
// same filters narrow /usage/models.
func (h *UsageHandler) Attribution(c *gin.Context) {
	dim, ok := attributionDims[c.Query("by")]
	if !ok {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "by must be one of project, application, cost_center, user")
		return
	}
	days := 7 // same default window as the other usage endpoints
	if d, err := strconv.Atoi(c.Query("days")); err == nil && d > 0 {
		days = d
	}
	limit := 10
	if l, err := strconv.Atoi(c.Query("limit")); err == nil && l > 0 {
		if l > 100 {
			l = 100
		}
		limit = l
	}
	page := 1
	if p, err := strconv.Atoi(c.Query("page")); err == nil && p > 0 {
		page = p
	}
	offset := (page - 1) * limit

	// Single-currency design: no detection, no row filtering.
	primaryCurrency := settings.PlatformCurrency()

	// Rows written before user_id existed are filed under the holder of their
	// key, as the user_id filter files them — so a person's row counts exactly
	// what a search for that person returns.
	groupExpr := "COALESCE(u." + dim.col + ", 0)"
	byUser := dim.col == "user_id"
	if byUser {
		groupExpr = "COALESCE(u.user_id, k.created_by_id, 0)"
	}
	since := time.Now().AddDate(0, 0, -days)
	// Filters run on usage_logs ALONE, as a subquery: applyTeamScope /
	// applyOrgScope emit UNQUALIFIED column names, which the api_keys join
	// would otherwise make ambiguous.
	buildWindowed := func() *gorm.DB {
		w := applyOrgScope(applyTeamScope(applyUsageFilters(h.db.WithContext(c.Request.Context()).
			Model(&model.UsageLog{}), c), c), c).
			Select("user_id", "project_id", "application_id", "cost_center_id", "api_key_id",
				"input_tokens", "output_tokens", "cost", "billable_cost", "cache_read_tokens", "cache_creation_tokens", "cache_discount", "cache_hit")
		if days > 0 {
			w = w.Where("created_at >= ?", since)
		}
		return w
	}
	overWindow := func() *gorm.DB {
		q := h.db.WithContext(c.Request.Context()).Table("(?) AS u", buildWindowed())
		if byUser {
			return q.Joins("LEFT JOIN api_keys k ON k.id = u.api_key_id")
		}
		return q
	}

	var total int64
	if err := overWindow().
		Select("COUNT(DISTINCT " + groupExpr + ")").
		Scan(&total).Error; err != nil {
		internalErr(c, err, "attribution count failed")
		return
	}

	var results []AttributionStat
	if err := overWindow().
		Select(groupExpr + " AS id, COUNT(*) AS total_requests, " +
			"COALESCE(SUM(u.input_tokens + u.output_tokens), 0) AS total_tokens, COALESCE(SUM(u.cost), 0) AS total_cost, " +
			"COALESCE(SUM(" + usageBillableAliasSQL + "), 0) AS total_billable_cost, " +
			"COALESCE(SUM(u.input_tokens), 0) AS input_tokens, COALESCE(SUM(u.cache_read_tokens), 0) AS cache_read_tokens, " +
			"COALESCE(SUM(u.cache_creation_tokens), 0) AS cache_creation_tokens, COUNT(CASE WHEN u.cache_read_tokens > 0 THEN 1 END) AS cache_requests, COALESCE(SUM(CASE WHEN u.cache_hit = FALSE THEN u.cache_discount END), 0) AS cache_discount").
		Group(groupExpr).
		Order("total_billable_cost DESC, " + groupExpr + " ASC").
		Offset(offset).
		Limit(limit).
		Scan(&results).Error; err != nil {
		internalErr(c, err, "attribution failed")
		return
	}

	ids := make([]int64, 0, len(results))
	for _, r := range results {
		if r.ID > 0 {
			ids = append(ids, r.ID)
		}
	}
	names := usageEntityNames(h.db.WithContext(c.Request.Context()), dim.table, dim.nameExpr, ids)
	for i := range results {
		if n, ok := names[results[i].ID]; ok {
			results[i].Name = n.Name
			results[i].Deleted = n.Deleted
		}
	}

	if !IsAdmin(c) {
		for i := range results {
			results[i].TotalCost = results[i].TotalBillableCost
			results[i].CacheDiscount = 0
		}
	}
	if results == nil {
		results = []AttributionStat{}
	}
	c.JSON(http.StatusOK, gin.H{
		"data":     results,
		"currency": primaryCurrency,
		"pagination": gin.H{
			"total":     total,
			"page":      page,
			"page_size": limit,
		},
	})
}

// --- Reconciliation Export ---

// --- Key usage summary (governance) ---

// keyUsageRow is the per-key aggregation served by KeyUsageSummary: three
// calendar windows (day / ISO week / month) in one row so the client can pair
// each key's spend with its own budget_period limit without a second request.
type keyUsageRow struct {
	ApiKeyID      int     `json:"api_key_id"`
	DayRequests   int64   `json:"day_requests"`
	DayCost       float64 `json:"day_cost"`
	WeekRequests  int64   `json:"week_requests"`
	WeekCost      float64 `json:"week_cost"`
	MonthRequests int64   `json:"month_requests"`
	MonthCost     float64 `json:"month_cost"`
}

// KeyUsageSummary aggregates real usage per API key over three calendar
// windows (today / current ISO week starting Monday / current month), using
// billable_cost — the same billing basis as reconciliation and budgets, and
// the same UTC day/week/month boundaries BudgetService.PeriodKey enforces.
// It backs the key list's budget-progress column and the detail drawer's
// traffic section, replacing the old client-side "sum the visible page"
// estimate. Scoped by org/team exactly like the key list itself, so a
// non-admin team member only ever sees their own team's consumption.
func (h *UsageHandler) KeyUsageSummary(c *gin.Context) {
	now := time.Now().UTC()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	isoWeekday := (int(now.Weekday()) + 6) % 7 // Mon=0 … Sun=6
	weekStart := dayStart.AddDate(0, 0, -isoWeekday)
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	var rows []keyUsageRow
	tx := applyOrgScope(applyTeamScope(h.db.WithContext(c.Request.Context()).
		Model(&model.UsageLog{}), c), c).
		Select("api_key_id, "+
			"COUNT(CASE WHEN created_at >= ? THEN 1 END) as day_requests, "+
			"COALESCE(SUM(CASE WHEN created_at >= ? THEN (CASE WHEN billable_cost > 0 THEN billable_cost ELSE cost END) END), 0) as day_cost, "+
			"COUNT(CASE WHEN created_at >= ? THEN 1 END) as week_requests, "+
			"COALESCE(SUM(CASE WHEN created_at >= ? THEN (CASE WHEN billable_cost > 0 THEN billable_cost ELSE cost END) END), 0) as week_cost, "+
			"COUNT(*) as month_requests, "+
			"COALESCE(SUM(CASE WHEN billable_cost > 0 THEN billable_cost ELSE cost END), 0) as month_cost",
			dayStart, dayStart, weekStart, weekStart).
		Where("created_at >= ? AND api_key_id IS NOT NULL", monthStart).
		Group("api_key_id").
		Scan(&rows)
	if tx.Error != nil {
		internalErr(c, tx.Error, "key usage summary failed")
		return
	}
	if rows == nil {
		rows = []keyUsageRow{}
	}
	c.JSON(http.StatusOK, gin.H{"data": rows})
}

type reconciliationRow struct {
	APIKeyID     *int64   `json:"api_key_id,omitempty"`
	KeyName      string   `json:"key_name"`
	KeyPrefix    string   `json:"key_prefix"`
	ModelUsed    string   `json:"model_used"`
	Requests     int64    `json:"requests"`
	InputTokens  int64    `json:"input_tokens"`
	OutputTokens int64    `json:"output_tokens"`
	ImageCount   int64    `json:"image_count"`
	UpstreamCost *float64 `json:"upstream_cost,omitempty"`
	BillableCost float64  `json:"billable_cost"`
	Profit       *float64 `json:"profit,omitempty"`
	// Prompt-cache token sums (subsets of input_tokens); both are subsets of
	// InputTokens, so a reader reconciles them against it, not against it plus.
	CacheReadTokens     int64 `json:"cache_read_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_tokens"`
	// CacheDiscount sums the recorded prompt-cache price adjustments (positive =
	// saved, negative = cache writes cost more than reads saved). NULL when no
	// row of the group recorded one, so the CSV can tell "nothing recorded"
	// from "recorded, zero".
	CacheDiscount *float64 `json:"cache_discount,omitempty"`
}

type reconciliationScanRow struct {
	APIKeyID            *int64
	KeyName             string
	KeyPrefix           string
	ModelUsed           string
	Requests            int64
	InputTokens         int64
	OutputTokens        int64
	ImageCount          int64
	UpstreamCost        float64
	BillableCost        float64
	Profit              float64
	CacheReadTokens     int64
	CacheCreationTokens int64
	CacheDiscount       *float64
}

type reconciliationQueryResult struct {
	rows      []reconciliationScanRow
	startDate string
	endDate   string
	days      int
	keyIDStr  string
}

// queryReconciliation runs the shared per-Key+Model aggregation used by both
// ReconciliationPreview (JSON, no export audit log) and ReconciliationExport
// (CSV, audited). Supports explicit start_date/end_date calendar dates in
// statsLoc (capped at reconciliationMaxDays) as well as legacy rolling days.
func (h *UsageHandler) queryReconciliation(c *gin.Context) (*reconciliationQueryResult, error) {
	days := 30
	if d, err := strconv.Atoi(c.Query("days")); err == nil && d > 0 {
		if d > reconciliationMaxDays {
			d = reconciliationMaxDays
		}
		days = d
	}
	keyIDStr := c.Query("key_id")
	if keyIDStr == "" {
		keyIDStr = c.Query("api_key_id")
	}

	q := h.db.WithContext(c.Request.Context()).
		Table("usage_logs AS u").
		Select(`u.api_key_id AS api_key_id,
			COALESCE(k.name, '') AS key_name, COALESCE(k.key_prefix, '') AS key_prefix,
			u.model_used,
			COUNT(*) AS requests,
			COALESCE(SUM(u.input_tokens), 0) AS input_tokens,
			COALESCE(SUM(u.output_tokens), 0) AS output_tokens,
			COALESCE(SUM(CASE WHEN u.status_code = 200 THEN u.image_count END), 0) AS image_count,
			COALESCE(SUM(u.cost), 0) AS upstream_cost,
			COALESCE(SUM(u.billable_cost), 0) AS billable_cost,
			COALESCE(SUM(u.billable_cost - u.cost), 0) AS profit,
			COALESCE(SUM(u.cache_read_tokens), 0) AS cache_read_tokens,
			COALESCE(SUM(u.cache_creation_tokens), 0) AS cache_creation_tokens,
			SUM(u.cache_discount) AS cache_discount`).
		Joins("LEFT JOIN api_keys k ON k.id = u.api_key_id")

	var startLabel, endLabel string
	startParam := c.Query("start_date")
	endParam := c.Query("end_date")
	if startParam != "" {
		if st, err := time.ParseInLocation("2006-01-02", startParam, statsLoc); err == nil {
			nowLocal := time.Now().In(statsLoc)
			var et time.Time
			if endParam != "" {
				if parsedEnd, err := time.ParseInLocation("2006-01-02", endParam, statsLoc); err == nil {
					et = parsedEnd
				}
			}
			if et.IsZero() {
				et = time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, statsLoc)
			}
			if et.Before(st) {
				et = st
			}
			if int(et.Sub(st).Hours()/24)+1 > reconciliationMaxDays {
				st = et.AddDate(0, 0, -(reconciliationMaxDays - 1))
			}
			q = q.Where("u.created_at >= ? AND u.created_at < ?", st, et.AddDate(0, 0, 1))
			startLabel = st.Format("2006-01-02")
			endLabel = et.Format("2006-01-02")
			days = int(et.Sub(st).Hours()/24) + 1
		}
	}
	if startLabel == "" {
		q = q.Where("u.created_at >= ?", time.Now().AddDate(0, 0, -days))
		startLabel = time.Now().AddDate(0, 0, -days).Format("2006-01-02")
		endLabel = time.Now().Format("2006-01-02")
	}

	// The rule of applyTeamScope, on this query's aliased columns.
	switch {
	case IsAdmin(c):
	case IsOrgAdmin(c):
		if GetOrgID(c) <= 0 {
			q = q.Where("1 = 0")
		}
	case GetTeamID(c) > 0:
		q = q.Where("u.team_id = ?", GetTeamID(c))
	default:
		q = q.Where("1 = 0")
	}
	if orgID := GetOrgID(c); orgID != 0 {
		q = q.Where("u.org_id = ?", orgID)
	}
	if keyIDStr != "" {
		q = q.Where("u.api_key_id = ?", keyIDStr)
	}
	if teamID := c.Query("team_id"); teamID != "" {
		q = q.Where("u.team_id = ?", teamID)
	}
	if modelName := c.Query("model"); modelName != "" {
		q = q.Where("u.model_requested = ?", modelName)
	}
	if c.Query("exclude_test") == "true" {
		q = excludeSyntheticTraffic(q, "u.route_type")
	}

	var rows []reconciliationScanRow
	if err := q.Group("u.api_key_id, k.name, k.key_prefix, u.model_used").
		Order("billable_cost DESC").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	return &reconciliationQueryResult{
		rows:      rows,
		startDate: startLabel,
		endDate:   endLabel,
		days:      days,
		keyIDStr:  keyIDStr,
	}, nil
}

// csvSafe quotes CSV fields containing delimiters/quotes/newlines and neutralizes
// leading spreadsheet formula characters (=, +, -, @) to prevent CSV injection.
// Shared across Community (ReconciliationExport) and Commercial overlays (ExportCSV,
// audit export, datalens export).
func csvSafe(s string) string {
	if s == "" {
		return ""
	}
	needsQuote := strings.ContainsAny(s, `,"`+"\n\r") || strings.HasPrefix(s, "\t") || strings.HasPrefix(s, "\r")
	if !needsQuote && (strings.HasPrefix(s, "=") || strings.HasPrefix(s, "+") || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "@")) {
		s = "'" + s
		needsQuote = true
	}
	s = strings.ReplaceAll(s, `"`, `""`)
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	if needsQuote {
		return `"` + s + `"`
	}
	return s
}

const reconciliationMaxDays = 366

// ReconciliationPreview GET /admin/api/usage/reconciliation returns the
// reconciliation table as structured JSON without writing an export audit entry.
func (h *UsageHandler) ReconciliationPreview(c *gin.Context) {
	res, err := h.queryReconciliation(c)
	if err != nil {
		internalErr(c, err, "reconciliation preview failed")
		return
	}
	isAdmin := IsAdmin(c)
	out := make([]reconciliationRow, 0, len(res.rows))
	for _, r := range res.rows {
		item := reconciliationRow{
			APIKeyID:            r.APIKeyID,
			KeyName:             r.KeyName,
			KeyPrefix:           r.KeyPrefix,
			ModelUsed:           r.ModelUsed,
			Requests:            r.Requests,
			InputTokens:         r.InputTokens,
			OutputTokens:        r.OutputTokens,
			ImageCount:          r.ImageCount,
			BillableCost:        r.BillableCost,
			CacheReadTokens:     r.CacheReadTokens,
			CacheCreationTokens: r.CacheCreationTokens,
		}
		if isAdmin {
			up := r.UpstreamCost
			item.UpstreamCost = &up
			if r.BillableCost > 0 {
				pr := r.Profit
				item.Profit = &pr
			}
			item.CacheDiscount = r.CacheDiscount
		}
		out = append(out, item)
	}
	costBasis := "billable"
	if isAdmin {
		costBasis = "dual"
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"start_date": res.startDate,
		"end_date":   res.endDate,
		"currency":   settings.PlatformCurrency(),
		"cost_basis": costBasis,
		"rows":       out,
	}})
}

// ReconciliationExport exports per-Key+Model aggregated usage as CSV for
// customer billing reconciliation. Uses /usage/reconciliation/export path
// to avoid conflicting with the Enterprise-gated /usage/export.
func (h *UsageHandler) ReconciliationExport(c *gin.Context) {
	res, err := h.queryReconciliation(c)
	if err != nil {
		internalErr(c, err, "reconciliation export failed")
		return
	}

	// Build CSV with UTF-8 BOM for Excel compatibility.
	var buf bytes.Buffer
	buf.Write([]byte{0xEF, 0xBB, 0xBF}) // UTF-8 BOM
	fmt.Fprintf(&buf, "# 日期范围: %s ~ %s\n", res.startDate, res.endDate)
	// The cache columns are appended AFTER the historical ones so parsers that
	// read by position keep working.
	buf.WriteString("Key名称,Key前缀,模型,请求数,Input Tokens,Output Tokens,图片数,上游成本,计费成本,利润,币种,缓存读取Token,缓存写入Token,缓存折扣额\n")
	isAdmin := IsAdmin(c)
	for _, r := range res.rows {
		// Keep all 14 CSV columns in position so position-based parsers (including
		// the console preview) remain intact; mask upstream-basis cells for non-admin
		// callers so upstream procurement cost, profit, and cache discount are not leaked.
		upstreamCost := ""
		profit := "-"
		cacheDiscount := ""
		if isAdmin {
			upstreamCost = strconv.FormatFloat(r.UpstreamCost, 'f', 4, 64)
			if r.BillableCost > 0 {
				profit = strconv.FormatFloat(r.Profit, 'f', 4, 64)
			}
			if r.CacheDiscount != nil {
				cacheDiscount = strconv.FormatFloat(*r.CacheDiscount, 'f', 4, 64)
			}
		}
		fmt.Fprintf(&buf, "%s,%s,%s,%d,%d,%d,%d,%s,%.4f,%s,%s,%d,%d,%s\n",
			csvSafe(r.KeyName), csvSafe(r.KeyPrefix), csvSafe(r.ModelUsed), r.Requests,
			r.InputTokens, r.OutputTokens, r.ImageCount,
			upstreamCost, r.BillableCost, profit, csvSafe(settings.PlatformCurrency()),
			r.CacheReadTokens, r.CacheCreationTokens, cacheDiscount)
	}

	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=\"reconciliation-%s.csv\"", res.endDate))
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "usage:export_reconciliation", "usage", "", fmt.Sprintf("reconciliation-%s.csv", res.endDate), service.AuditDetail(map[string]any{"days": res.days, "start_date": res.startDate, "end_date": res.endDate, "key_id": res.keyIDStr, "rows": len(res.rows)}))
	}
	c.Data(http.StatusOK, "text/csv; charset=utf-8", buf.Bytes())
}

// --- Sessions server-side aggregation ---

type usageSessionRow struct {
	SessionID    string  `json:"session_id"`
	FirstAt      string  `json:"first_at"`
	LastAt       string  `json:"last_at"`
	Requests     int64   `json:"requests"`
	Errors       int64   `json:"errors"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	TotalTokens  int64   `json:"total_tokens"`
	Cost         float64 `json:"cost"`
	BillableCost float64 `json:"billable_cost"`
	APIKeyID     *int64  `json:"api_key_id,omitempty"`
	APIKeyName   string  `json:"api_key_name,omitempty"`
	TeamID       *int64  `json:"team_id,omitempty"`
	TeamName     string  `json:"team_name,omitempty"`
	Currency     string  `json:"currency"`
}

// Sessions GET /admin/api/usage/sessions aggregates usage logs server-side by
// session_id with full pagination and sorting so high-volume workspaces are no
// longer capped at client-side merging of 2,000 rows.
func (h *UsageHandler) Sessions(c *gin.Context) {
	defaultStart := defaultUsageWindowStart(c)
	base := func() *gorm.DB {
		return applyOrgScope(applyTeamScope(applyUsageFiltersSince(h.db.WithContext(c.Request.Context()).Model(&model.UsageLog{}), c, defaultStart), c), c)
	}

	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	offset := (page - 1) * pageSize

	var totalSessions int64
	if err := base().
		Where("usage_logs.session_id IS NOT NULL AND usage_logs.session_id <> ''").
		Distinct("usage_logs.session_id").
		Count(&totalSessions).Error; err != nil {
		internalErr(c, err, "usage sessions count failed")
		return
	}

	var withoutSession int64
	if err := base().
		Where("usage_logs.session_id IS NULL OR usage_logs.session_id = ''").
		Count(&withoutSession).Error; err != nil {
		internalErr(c, err, "usage sessions without-id count failed")
		return
	}

	orderBy := "last_at DESC, session_id ASC"
	switch c.Query("sort") {
	case "cost":
		if IsAdmin(c) {
			orderBy = "cost DESC, last_at DESC"
		} else {
			orderBy = "billable_cost DESC, last_at DESC"
		}
	case "billable_cost":
		orderBy = "billable_cost DESC, last_at DESC"
	case "requests":
		orderBy = "requests DESC, last_at DESC"
	case "tokens":
		orderBy = "total_tokens DESC, last_at DESC"
	}

	var rows []usageSessionRow
	if err := base().
		Where("usage_logs.session_id IS NOT NULL AND usage_logs.session_id <> ''").
		Select("usage_logs.session_id AS session_id, " +
			"MIN(usage_logs.created_at) AS first_at, " +
			"MAX(usage_logs.created_at) AS last_at, " +
			"COUNT(*) AS requests, " +
			"COUNT(CASE WHEN usage_logs.status_code >= 400 THEN 1 END) AS errors, " +
			"COALESCE(SUM(usage_logs.input_tokens), 0) AS input_tokens, " +
			"COALESCE(SUM(usage_logs.output_tokens), 0) AS output_tokens, " +
			"COALESCE(SUM(usage_logs.input_tokens + usage_logs.output_tokens), 0) AS total_tokens, " +
			"COALESCE(SUM(usage_logs.cost), 0) AS cost, " +
			"COALESCE(SUM(" + usageBillableSQL + "), 0) AS billable_cost, " +
			"MAX(usage_logs.api_key_id) AS api_key_id, " +
			"MAX(usage_logs.team_id) AS team_id").
		Group("usage_logs.session_id").
		Order(orderBy).
		Offset(offset).
		Limit(pageSize).
		Scan(&rows).Error; err != nil {
		internalErr(c, err, "usage sessions query failed")
		return
	}

	// Best-effort resolve display names for keys and teams.
	keyIDs := make([]int64, 0, len(rows))
	teamIDs := make([]int64, 0, len(rows))
	seenK, seenT := map[int64]bool{}, map[int64]bool{}
	for i := range rows {
		if rows[i].APIKeyID != nil && *rows[i].APIKeyID > 0 && !seenK[*rows[i].APIKeyID] {
			seenK[*rows[i].APIKeyID] = true
			keyIDs = append(keyIDs, *rows[i].APIKeyID)
		}
		if rows[i].TeamID != nil && *rows[i].TeamID > 0 && !seenT[*rows[i].TeamID] {
			seenT[*rows[i].TeamID] = true
			teamIDs = append(teamIDs, *rows[i].TeamID)
		}
	}
	keyNames := map[int64]string{}
	if len(keyIDs) > 0 {
		var ks []struct {
			ID   int64
			Name string
		}
		if h.db.WithContext(c.Request.Context()).Table("api_keys").Select("id, name").Where("id IN ?", keyIDs).Find(&ks).Error == nil {
			for _, k := range ks {
				keyNames[k.ID] = k.Name
			}
		}
	}
	teamNames := map[int64]string{}
	if len(teamIDs) > 0 {
		var ts []struct {
			ID          int64
			Name        string
			DisplayName string
		}
		if h.db.WithContext(c.Request.Context()).Table("teams").Select("id, name, display_name").Where("id IN ?", teamIDs).Find(&ts).Error == nil {
			for _, tm := range ts {
				if tm.DisplayName != "" {
					teamNames[tm.ID] = tm.DisplayName
				} else {
					teamNames[tm.ID] = tm.Name
				}
			}
		}
	}

	isAdmin := IsAdmin(c)
	cur := settings.PlatformCurrency()
	for i := range rows {
		rows[i].Currency = cur
		if !isAdmin {
			rows[i].Cost = rows[i].BillableCost
		}
		if rows[i].APIKeyID != nil {
			rows[i].APIKeyName = keyNames[*rows[i].APIKeyID]
		}
		if rows[i].TeamID != nil {
			rows[i].TeamName = teamNames[*rows[i].TeamID]
		}
	}
	if rows == nil {
		rows = []usageSessionRow{}
	}
	c.JSON(http.StatusOK, gin.H{
		"data":                  rows,
		"without_session_count": withoutSession,
		"pagination": gin.H{
			"total":     totalSessions,
			"page":      page,
			"page_size": pageSize,
		},
	})
}
