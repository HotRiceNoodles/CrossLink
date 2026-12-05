package admin

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

// 复制使用服务端快照，避免从已脱敏的列表响应重建引擎配置。
func (h *GuardrailHandler) CopyRule(c *gin.Context) {
	var input struct {
		Name string `json:"name" binding:"required,max=255"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "guardrail:copy", "guardrail", c.Param("id"), "", service.AuditDetail(map[string]any{"reason": ErrInvalidRequest}))
		}
		errorResp(c, 400, ErrInvalidRequest, "请填写副本名称")
		return
	}
	sourceID := parseID(c.Param("id"))
	var r guardrail.GuardrailRule
	q := h.db.WithContext(c.Request.Context())
	if org := GetOrgID(c); org != 0 {
		q = q.Where("org_id=?", org)
	}
	if err := q.First(&r, sourceID).Error; err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "guardrail:copy", "guardrail", c.Param("id"), input.Name, service.AuditDetail(map[string]any{"reason": ErrRuleNotFound}))
		}
		errorResp(c, 404, ErrRuleNotFound, "规则不存在")
		return
	}
	sourceName := r.Name
	if !h.setScope(c, &r, nil, nil) || !h.validateReviewRule(c, &r) {
		return
	}
	if _, err := guardrail.CreateEngine(r.Type, json.RawMessage(r.Config)); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "guardrail:copy", "guardrail", fmt.Sprintf("%d", sourceID), input.Name, service.AuditDetail(map[string]any{"reason": ErrInvalidConfig}))
		}
		errorResp(c, 400, ErrInvalidConfig, "源配置无效")
		return
	}
	if err := guardrail.ValidateRuleAction(r.Type, r.Action); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "guardrail:copy", "guardrail", fmt.Sprintf("%d", sourceID), input.Name, service.AuditDetail(map[string]any{"reason": ErrInvalidAction}))
		}
		errorResp(c, 400, ErrInvalidAction, err.Error())
		return
	}
	r.ID, r.Version, r.Enabled, r.Name = 0, 1, false, input.Name
	r.CreatedAt, r.UpdatedAt = time.Time{}, time.Time{}
	if err := versionedCreate(c, h.db, &r); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "guardrail:copy", "guardrail", fmt.Sprintf("%d", sourceID), input.Name, service.AuditDetail(map[string]any{"reason": "copy_failed", "error": err.Error()}))
		}
		internalErr(c, err, "copy guardrail rule")
		return
	}
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "guardrail:copy", "guardrail", fmt.Sprintf("%d", r.ID), r.Name, service.AuditDetail(map[string]any{
			"source_rule_id":   sourceID,
			"source_rule_name": sourceName,
			"type":             r.Type,
			"action":           r.Action,
		}))
	}
	c.JSON(201, gin.H{"data": sanitizeRule(r)})
}
