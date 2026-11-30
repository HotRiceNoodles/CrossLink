package admin

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/crosslink/internal/behavior"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
)

// BehaviorHandler 是行为基线异常台账的管理面（规划冻结 v4.0 §5.9/§5.6；
// D4：台账 CRUD 属 Community 机制，路由以 behavior:view/manage 动作位定档 Pro）。
//
// confirm/dismiss 为终态裁决：只接受 open 事件（终态不可重开/改判，D16），
// 同时按 §5.6 公式把反馈写进 behavior_tolerances（永不改写基线数据，D10）。
type BehaviorHandler struct {
	db        *gorm.DB
	auditSvc  *service.AuditService // nil in Community
	enabledFn func() bool           // 运行时开关源（settings.behavior_enabled；nil=视为开）
}

func NewBehaviorHandler(db *gorm.DB, auditSvc *service.AuditService, enabledFn func() bool) *BehaviorHandler {
	if enabledFn == nil {
		enabledFn = func() bool { return true }
	}
	return &BehaviorHandler{db: db, auditSvc: auditSvc, enabledFn: enabledFn}
}

// behaviorEntityCondition is the tenant scope for the behavior tables keyed
// by (entity_type, entity_id) — rollups, baselines, seen categories and
// fingerprints carry no org_id of their own. An entity is visible when it is
// the caller's org itself, or an API key that belongs to that org. The
// platform admin sees everything; ok is false when the caller is a non-admin
// without an org, who must see nothing at all.
func behaviorEntityCondition(c *gin.Context) (cond string, args []any, ok bool) {
	if IsAdmin(c) {
		return "", nil, true
	}
	orgID := GetOrgID(c)
	if orgID <= 0 {
		return "1 = 0", nil, true
	}
	return "(entity_type = 'org' AND entity_id = ?) OR (entity_type = 'key' AND entity_id IN (SELECT id FROM api_keys WHERE org_id = ?))",
		[]any{orgID, orgID}, true
}

// behaviorEntityScope is behaviorEntityCondition applied to a query builder.
func behaviorEntityScope(query *gorm.DB, c *gin.Context) *gorm.DB {
	cond, args, ok := behaviorEntityCondition(c)
	if !ok {
		return query.Where("1 = 0")
	}
	if cond == "" {
		return query
	}
	return query.Where(cond, args...)
}

// Status GET /admin/api/behavior/status —— 部署诊断入口（五轮验收 ①）：
// 回答"已安装但为什么没在学习"——enabled 开关、作业锁活性（租约是否新鲜）、
// 各表计数、最近一轮学习时间与 staleness 判定（>2h 无新快照即 stale）。
// 平台管理员看全局；其他调用方只看本组织的实体，作业锁属全局运行态不返回。
func (h *BehaviorHandler) Status(c *gin.Context) {
	ctx := c.Request.Context()
	now := time.Now().UTC()

	var locks []model.BehaviorJobLock
	if IsAdmin(c) {
		_ = h.db.WithContext(ctx).Find(&locks).Error
	}
	jobs := make([]gin.H, 0, len(locks))
	for _, l := range locks {
		jobs = append(jobs, gin.H{
			"job": l.Job, "fence": l.Fence,
			"lease_until": l.LeaseUntil, "lease_active": l.LeaseUntil.After(now),
		})
	}
	countEntities := func(m interface{}) int64 {
		var n int64
		if err := behaviorEntityScope(h.db.WithContext(ctx).Model(m), c).Count(&n).Error; err != nil {
			return -1
		}
		return n
	}
	countAnomalies := func() int64 {
		var n int64
		if err := scopeOrg(h.db.WithContext(ctx).Model(&model.BehaviorAnomaly{}), c).Count(&n).Error; err != nil {
			return -1
		}
		return n
	}
	var openAnoms, fpCandidates int64
	scopeOrg(h.db.WithContext(ctx).Model(&model.BehaviorAnomaly{}), c).Where("status = ?", "open").Count(&openAnoms)
	behaviorEntityScope(h.db.WithContext(ctx).Model(&model.BehaviorFingerprint{}), c).Where("status = ?", "candidate").Count(&fpCandidates)

	// 最近学习时间：取 computed_at 最新的一行（真实列扫描——MAX() 聚合在
	// sqlite 下返回字符串,扫不进 *time.Time,实测踩坑）。
	var latest model.BehaviorBaseline
	var lastComputed *time.Time
	if err := behaviorEntityScope(h.db.WithContext(ctx).Model(&model.BehaviorBaseline{}), c).
		Select("computed_at").
		Order("computed_at DESC").
		First(&latest).Error; err == nil {
		tt := latest.ComputedAt.UTC()
		lastComputed = &tt
	}
	stale := h.enabledFn() && (lastComputed == nil || now.Sub(*lastComputed) > 2*time.Hour)
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"enabled": h.enabledFn(),
		"jobs":    jobs,
		"counts": gin.H{
			"rollups":                countEntities(&model.BehaviorRollup{}),
			"baselines":              countEntities(&model.BehaviorBaseline{}),
			"seen_categories":        countEntities(&model.BehaviorSeenCategory{}),
			"anomalies_total":        countAnomalies(),
			"anomalies_open":         openAnoms,
			"fingerprints_candidate": fpCandidates,
		},
		"last_baseline_computed_at": lastComputed,
		"learning_stale":            stale,
	}})
}

var validAnomalyStatus = map[string]bool{
	behavior.AnomalyStatusOpen: true, behavior.AnomalyStatusConfirmed: true,
	behavior.AnomalyStatusDismissed: true, behavior.AnomalyStatusExpired: true,
}

// ListAnomalies GET /admin/api/behavior/anomalies
// 筛选：status / band / entity_type / entity_id / org_id；分页 page、page_size。
func (h *BehaviorHandler) ListAnomalies(c *gin.Context) {
	q := scopeOrg(h.db.WithContext(c.Request.Context()).Model(&model.BehaviorAnomaly{}), c)
	if s := c.Query("status"); s != "" {
		if !validAnomalyStatus[s] {
			errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "status must be one of open|confirmed|dismissed|expired")
			return
		}
		q = q.Where("status = ?", s)
	}
	if b := c.Query("band"); b != "" {
		q = q.Where("band = ?", b)
	}
	if et := c.Query("entity_type"); et != "" {
		q = q.Where("entity_type = ?", et)
	}
	if eid := parseID(c.Query("entity_id")); eid != 0 {
		q = q.Where("entity_id = ?", eid)
	}
	// Narrowing to another org is a platform-admin filter; everyone else is
	// already pinned to their own by scopeOrg.
	if oid := parseID(c.Query("org_id")); oid != 0 && IsAdmin(c) {
		q = q.Where("org_id = ?", oid)
	}

	page, pageSize := 1, 20
	if v, err := strconv.Atoi(c.Query("page")); err == nil && v > 0 {
		page = v
	}
	if v, err := strconv.Atoi(c.Query("page_size")); err == nil && v > 0 {
		pageSize = v
	}
	if pageSize > 100 {
		pageSize = 100
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		internalErr(c, err, "count anomalies failed")
		return
	}
	var rows []model.BehaviorAnomaly
	if err := q.Order("last_hit_at DESC").
		Offset((page - 1) * pageSize).Limit(pageSize).
		Find(&rows).Error; err != nil {
		internalErr(c, err, "list anomalies failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": rows, "total": total, "page": page, "page_size": pageSize})
}

// GetAnomaly GET /admin/api/behavior/anomalies/:id
func (h *BehaviorHandler) GetAnomaly(c *gin.Context) {
	id := parseID(c.Param("id"))
	if id == 0 {
		errorResp(c, http.StatusBadRequest, ErrInvalidID, "invalid id")
		return
	}
	var ev model.BehaviorAnomaly
	if err := scopeOrg(h.db.WithContext(c.Request.Context()).Model(&model.BehaviorAnomaly{}), c).First(&ev, id).Error; err != nil {
		errorResp(c, http.StatusNotFound, ErrNotFound, "not found")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": ev})
}

// Confirm POST /admin/api/behavior/anomalies/:id/confirm —— 判定为真异常（终态）。
func (h *BehaviorHandler) Confirm(c *gin.Context) { h.decide(c, behavior.AnomalyStatusConfirmed) }

// Dismiss POST /admin/api/behavior/anomalies/:id/dismiss —— 判定为误报（终态）。
func (h *BehaviorHandler) Dismiss(c *gin.Context) { h.decide(c, behavior.AnomalyStatusDismissed) }

func (h *BehaviorHandler) decide(c *gin.Context, decision string) {
	id := parseID(c.Param("id"))
	if id == 0 {
		errorResp(c, http.StatusBadRequest, ErrInvalidID, "invalid id")
		return
	}
	ctx := c.Request.Context()
	var ev model.BehaviorAnomaly
	if err := scopeOrg(h.db.WithContext(ctx).Model(&model.BehaviorAnomaly{}), c).First(&ev, id).Error; err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "behavior:"+decision, "behavior_anomaly", c.Param("id"), "", service.AuditDetail(map[string]any{"reason": "not_found"}))
		}
		errorResp(c, http.StatusNotFound, ErrNotFound, "not found")
		return
	}
	if ev.Status != behavior.AnomalyStatusOpen {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "behavior:"+decision, "behavior_anomaly", c.Param("id"), "", service.AuditDetail(map[string]any{"reason": "terminal_state", "current_status": ev.Status}))
		}
		// D16：confirmed/dismissed 为终态，不重开、不改判。
		errorResp(c, http.StatusConflict, ErrConflict, "event already "+ev.Status+" (terminal; a recurrence opens a new case)")
		return
	}

	decidedBy := ""
	if v, ok := c.Get("username"); ok {
		if s, _ := v.(string); s != "" {
			decidedBy = s
		}
	}
	now := time.Now().UTC()
	updates := map[string]any{
		"status":        decision,
		"decided_by":    decidedBy,
		"closed_reason": decision,
		"updated_at":    now,
	}
	if err := h.db.WithContext(ctx).Model(&model.BehaviorAnomaly{}).Where("id = ?", id).Updates(updates).Error; err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "behavior:"+decision, "behavior_anomaly", c.Param("id"), "", service.AuditDetail(map[string]any{"reason": "internal_error", "error": err.Error()}))
		}
		internalErr(c, err, "decide anomaly failed")
		return
	}

	// 反馈闭环（§5.6/D10/D14）：只作用于事件命中过的维度，永不改写基线数据。
	// 反馈失败不回滚裁决（终态已落），但在响应里显式透出（不静默吞错）。
	dims := behavior.FiredDimensions("")
	if ev.Dimensions != nil {
		dims = behavior.FiredDimensions(*ev.Dimensions)
	}
	feedbackWarning := ""
	if len(dims) > 0 {
		if err := behavior.ApplyToleranceFeedback(ctx, h.db, ev.EntityType, ev.EntityID, decision, dims, now); err != nil {
			feedbackWarning = err.Error()
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "behavior:"+decision, "behavior_anomaly", c.Param("id"), "", service.AuditDetail(map[string]any{"reason": "tolerance_feedback_failed", "error": err.Error()}))
			}
		}
	}

	// M3 反馈闭环另一半（§5.6/D10）：confirmed 额外产出**行为指纹候选**，进入
	// 人在环复核（approve/retire 端点见下）——审批不自动生效（observe-only）。
	fingerprintNote := ""
	if decision == behavior.AnomalyStatusConfirmed {
		if cand := behavior.BuildFingerprintCandidate(&ev); cand != nil {
			if err := behavior.UpsertFingerprintCandidate(ctx, h.db, cand); err != nil {
				fingerprintNote = "fingerprint candidate write failed: " + err.Error()
				if h.auditSvc != nil {
					h.auditSvc.LogFailure(c, "behavior:"+decision, "behavior_anomaly", c.Param("id"), "", service.AuditDetail(map[string]any{"reason": "fingerprint_candidate_failed", "error": err.Error()}))
				}
			} else {
				fingerprintNote = cand.DimensionSet
			}
		}
	}

	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "behavior:"+decision, "behavior_anomaly", c.Param("id"), ev.Band, service.AuditDetail(map[string]any{
			"entity_type": ev.EntityType, "entity_id": ev.EntityID,
			"band": ev.Band, "hit_count": ev.HitCount, "dimensions": dims,
			"fingerprint_candidate": fingerprintNote,
		}))
	}
	resp := gin.H{"data": gin.H{"id": id, "status": decision, "decided_by": decidedBy}}
	if feedbackWarning != "" {
		resp["tolerance_warning"] = feedbackWarning
	}
	if fingerprintNote != "" {
		resp["fingerprint"] = fingerprintNote
	}
	c.JSON(http.StatusOK, resp)
}

// ListFingerprints GET /admin/api/behavior/fingerprints —— 候选/已批/已退清单。
func (h *BehaviorHandler) ListFingerprints(c *gin.Context) {
	q := behaviorEntityScope(h.db.WithContext(c.Request.Context()).Model(&model.BehaviorFingerprint{}), c)
	if s := c.Query("status"); s != "" {
		switch s {
		case "candidate", "approved", "retired":
		default:
			errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "status must be one of candidate|approved|retired")
			return
		}
		q = q.Where("status = ?", s)
	}
	page, pageSize := 1, 20
	if v, err := strconv.Atoi(c.Query("page")); err == nil && v > 0 {
		page = v
	}
	if v, err := strconv.Atoi(c.Query("page_size")); err == nil && v > 0 {
		pageSize = v
	}
	if pageSize > 100 {
		pageSize = 100
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		internalErr(c, err, "count fingerprints failed")
		return
	}
	var rows []model.BehaviorFingerprint
	if err := q.Order("updated_at DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&rows).Error; err != nil {
		internalErr(c, err, "list fingerprints failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": rows, "total": total, "page": page, "page_size": pageSize})
}

// decideFingerprint 是 approve/retire 的共用体：仅 candidate 可判（终态不可改）。
func (h *BehaviorHandler) decideFingerprint(c *gin.Context, status string) {
	id := parseID(c.Param("id"))
	if id == 0 {
		errorResp(c, http.StatusBadRequest, ErrInvalidID, "invalid id")
		return
	}
	ctx := c.Request.Context()
	var fp model.BehaviorFingerprint
	if err := behaviorEntityScope(h.db.WithContext(ctx).Model(&model.BehaviorFingerprint{}), c).First(&fp, id).Error; err != nil {
		errorResp(c, http.StatusNotFound, ErrNotFound, "not found")
		return
	}
	if fp.Status != "candidate" {
		// 终态不可改判（与台账裁决同纪律：复核结论优先，再现走新候选计数）。
		errorResp(c, http.StatusConflict, ErrConflict, "fingerprint already "+fp.Status+" (terminal)")
		return
	}
	decidedBy := ""
	if v, ok := c.Get("username"); ok {
		if s, _ := v.(string); s != "" {
			decidedBy = s
		}
	}
	if err := h.db.WithContext(ctx).Model(&model.BehaviorFingerprint{}).Where("id = ?", id).
		Updates(map[string]any{"status": status, "decided_by": decidedBy, "updated_at": time.Now().UTC()}).Error; err != nil {
		internalErr(c, err, "decide fingerprint failed")
		return
	}
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "behavior:fingerprint_"+status, "behavior_fingerprint", c.Param("id"), fp.DimensionSet, service.AuditDetail(map[string]any{
			"entity_type": fp.EntityType, "entity_id": fp.EntityID, "hit_count": fp.HitCount,
		}))
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"id": id, "status": status, "decided_by": decidedBy}})
}

// ApproveFingerprint POST /admin/api/behavior/fingerprints/:id/approve
// —— 记为已知异常模式；**不自动生效**（不触发任何处置，D2 observe-only）。
func (h *BehaviorHandler) ApproveFingerprint(c *gin.Context) { h.decideFingerprint(c, "approved") }

// RetireFingerprint POST /admin/api/behavior/fingerprints/:id/retire —— 误报模式退役。
func (h *BehaviorHandler) RetireFingerprint(c *gin.Context) { h.decideFingerprint(c, "retired") }

// Coverage GET /admin/api/behavior/coverage —— 基线覆盖率如实呈现（G0 门槛 5：
// 不允许静默无保护）。近 7 天有活动的实体 × 指标，标注是否已有基线。
func (h *BehaviorHandler) Coverage(c *gin.Context) {
	since := time.Now().UTC().Add(-7 * 24 * time.Hour)
	type coverRow struct {
		EntityType      string `json:"entity_type"`
		EntityID        int64  `json:"entity_id"`
		RollupMetrics   int    `json:"rollup_metrics"`
		BaselineMetrics int    `json:"baseline_metrics"`
		Protected       bool   `json:"protected"`
	}
	var rows []coverRow
	// Tenant scope goes inside the subquery so only the caller's entities reach
	// the join (an org-less non-admin sees nothing). It is appended in
	// parentheses: unbracketed, the OR in the tenant condition let its key
	// branch bypass the window and metric filters; and the platform admin's
	// empty condition must not leave a dangling AND.
	entityCond, entityArgs, _ := behaviorEntityCondition(c)
	entityFilter := ""
	if entityCond != "" {
		entityFilter = " AND (" + entityCond + ")"
	}
	err := h.db.WithContext(c.Request.Context()).Raw(`
SELECT r.entity_type AS entity_type, r.entity_id AS entity_id,
       COUNT(DISTINCT r.metric) AS rollup_metrics,
       COUNT(DISTINCT b.metric) AS baseline_metrics
FROM (
    SELECT DISTINCT entity_type, entity_id, metric
    FROM behavior_rollups
    WHERE granularity = 'hour' AND bucket_ts >= ?
      AND metric NOT LIKE 'model:%' AND metric NOT LIKE 'grule:%'`+entityFilter+`
) r
LEFT JOIN behavior_baselines b
  ON b.entity_type = r.entity_type AND b.entity_id = r.entity_id AND b.metric = r.metric
GROUP BY r.entity_type, r.entity_id
ORDER BY r.entity_type, r.entity_id`, append([]any{since}, entityArgs...)...).Scan(&rows).Error
	if err != nil {
		internalErr(c, err, "coverage query failed")
		return
	}
	for i := range rows {
		rows[i].Protected = rows[i].BaselineMetrics >= rows[i].RollupMetrics
	}
	c.JSON(http.StatusOK, gin.H{"data": rows})
}
