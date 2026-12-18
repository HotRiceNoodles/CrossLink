package admin

/* ProviderHealth —— 运行时熔断视图（2026-11-10）：
   熔断是 HealthTracker 的进程内存态（不落库、不改 provider/model 的 status 字段、
   到期自动半开恢复），控制台此前完全不可见。本文件把活跃电路（open/half_open）
   透出给「容灾与重试」页，并提供管理员强制恢复——等价于对该电路执行进程内重建，
   替代"等冷却/重启进程"两种极端。closed 电路不返回（无运营意义）。 */

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// SetHealthTracker injects the runtime health tracker. Called from app.go after
// construction (same pattern as SetFixtureStore).
func (h *ProviderHandler) SetHealthTracker(t *provider.HealthTracker) { h.health = t }

// SetProbeStore injects the health prober's result store (SetProbeStore is
// called from app.go next to SetHealthTracker). Nil-safe: without it the
// health view simply carries an empty probes list.
func (h *ProviderHandler) SetProbeStore(s service.ProbeStore) { h.probeStore = s }

// SetProbeSettings injects the console-facing health-probe settings, read
// from LoadResilienceConfig so the view and the prober agree on what is on
// and how often it runs. Nil = the off-by-default shape.
func (h *ProviderHandler) SetProbeSettings(fn func() (enabled bool, interval int)) {
	h.probeSettings = fn
}

// probeSettingsView is the health_probe object of GET /admin/api/providers/health.
type probeSettingsView struct {
	Enabled  bool `json:"enabled"`
	Interval int  `json:"interval"`
}

// providerProbeDTO is the latest probe outcome of one (provider, model) pair —
// runtime facts only, no provider connection detail (same discipline as
// providerCircuitDTO).
type providerProbeDTO struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// Status ok | error | rate_limited.
	Status    string `json:"status"`
	LatencyMs int64  `json:"latency_ms"`
	At        int64  `json:"at"` // unix seconds
	Error     string `json:"error,omitempty"`
}

// providerCircuitDTO 是对外字段白名单：只有运行时电路事实，绝不含供应商连接
// 信息（base_url/密钥等，纪律同 pat_read 的 patHealthProviderDTO）。
type providerCircuitDTO struct {
	Provider string `json:"provider"`
	Model    string `json:"model"` // "" = 账号级电路（整供应商），非空 = 模型级
	// AccountID 非 0 = 套餐池账号电路（键为 "<provider>#acc:<id>"）：此时 Provider 是
	// 所属服务商，电路只对这一个上游账号生效，同池其它账号不受影响。
	AccountID int64  `json:"account_id,omitempty"`
	State     string `json:"state"` // open | half_open
	Kind      string `json:"kind"`  // persistent | transient | quota_window
	// OpenUntil 冷却截止（RFC3339）；half_open 时已过期但仍列出（等待探测结论）
	OpenUntil *time.Time `json:"open_until,omitempty"`
	// RecoverInSeconds 半开预计自动恢复剩余秒数；half_open=0（已可被试探）
	RecoverInSeconds int64  `json:"recover_in_seconds"`
	OpenCount        int    `json:"open_count"` // 连续打开次数（指数升级因子）
	ErrorType        string `json:"error_type,omitempty"`
	ErrorMessage     string `json:"error_message,omitempty"`
}

// Circuits GET /admin/api/providers/health —— 当前活跃熔断（只读快照）。
// 多实例部署时熔断态每进程一份：响应标注 server_now 供前端无偏倒计时，
// 消费方应向各网关实例分别取数或按实例标注（单实例部署如实直读）。
func (h *ProviderHandler) Circuits(c *gin.Context) {
	if h.health == nil {
		errorResp(c, http.StatusServiceUnavailable, "health_tracker_unavailable", "health tracker not wired")
		return
	}
	now := time.Now()
	rows := make([]providerCircuitDTO, 0)
	for _, s := range h.health.Snapshot() {
		if s.State == provider.CircuitClosed.String() {
			continue // 只透出活跃电路；closed 是常态不产生噪音
		}
		row := providerCircuitDTO{
			Provider:     s.Provider,
			Model:        s.Model,
			State:        s.State,
			Kind:         s.Kind,
			OpenCount:    s.OpenCount,
			ErrorType:    s.LastErrorType,
			ErrorMessage: truncateStr(s.LastErrorMessage, 160),
		}
		if name, accountID, ok := provider.ParseAccountHealthKey(s.Provider); ok {
			row.Provider, row.AccountID = name, accountID
		}
		if !s.Until.IsZero() {
			t := s.Until
			row.OpenUntil = &t
			if d := t.Sub(now); d > 0 {
				row.RecoverInSeconds = int64(d.Seconds()) + 1 // 向上取整，展示不早于实际
			}
		}
		rows = append(rows, row)
	}
	// 主动探测（000141 设计 §5）：最近一次探测结果（新→旧）与探测设置。
	// probeStore 未注入时 probes 是空数组（不是 null，前端直接 v-for）。
	probes := make([]providerProbeDTO, 0)
	if h.probeStore != nil {
		if stored, err := h.probeStore.ListProbes(c.Request.Context()); err == nil {
			for _, r := range stored {
				probes = append(probes, providerProbeDTO{
					Provider:  r.Provider,
					Model:     r.Model,
					Status:    r.Status,
					LatencyMs: r.LatencyMs,
					At:        r.At,
					Error:     r.Error,
				})
			}
		}
	}
	settings := probeSettingsView{Interval: 300} // LoadResilienceConfig 的默认档
	if h.probeSettings != nil {
		settings.Enabled, settings.Interval = h.probeSettings()
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"server_now":   now.UTC(),
		"circuits":     rows,
		"probes":       probes,
		"health_probe": settings,
	}})
}

// ResetCircuit POST /admin/api/providers/health/reset —— 管理员强制闭合电路。
// 绕过 C1 竞态保护是有意的：C1 防的是"自动成功误擦刚设置的持久熔断"，
// 手动恢复是显式运维意图（记审计）。绕过不等价于无保护——下一次真实失败
// 会立刻重新打开电路，保护语义完整。
//
// account_id 非 0 时目标是套餐池里的一个账号：闭合它的全部电路并解除共享冷却，
// 与 /providers/:id/accounts/:accountId/reset-cooldown 等价，按「服务商名 + 账号 id」
// 寻址，供熔断视图（provider + account_id）直接操作。
func (h *ProviderHandler) ResetCircuit(c *gin.Context) {
	if h.health == nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:update", "provider_circuit", "", "", service.AuditDetail(map[string]any{"reason": "health_tracker_unavailable"}))
		}
		errorResp(c, http.StatusServiceUnavailable, "health_tracker_unavailable", "health tracker not wired")
		return
	}
	var input struct {
		Provider  string `json:"provider" binding:"required"`
		Model     string `json:"model"`
		AccountID int64  `json:"account_id"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:update", "provider_circuit", input.Provider, input.Provider, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	input.Provider = strings.TrimSpace(input.Provider)
	if input.Provider == "" {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:update", "provider_circuit", input.Provider, input.Provider, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "provider must not be empty")
		return
	}
	if input.AccountID < 0 {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "account_id must be a positive integer")
		return
	}
	if input.AccountID > 0 {
		h.resetAccountCircuit(c, input.Provider, input.AccountID)
		return
	}
	h.health.ForceClear(input.Provider, input.Model)
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "provider:update", "provider_circuit", input.Provider, input.Provider,
			service.AuditDetail(map[string]any{"action": "circuit_reset", "provider": input.Provider, "model": input.Model}))
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"reset": true, "provider": input.Provider, "model": input.Model}})
}

// resetAccountCircuit closes every circuit of one pool account and lifts its
// shared cooldown (Redis and the persisted row). The provider is resolved by
// name inside the caller's org, so an account id alone cannot reach another
// org's account. It writes the response itself.
func (h *ProviderHandler) resetAccountCircuit(c *gin.Context, providerName string, accountID int64) {
	auditFailure := func(reason string, err error) {
		if h.auditSvc != nil {
			detail := map[string]any{"provider": providerName, "account_id": accountID, "reason": reason}
			if err != nil {
				detail["error"] = err.Error()
			}
			h.auditSvc.LogFailure(c, "provider:account:reset-cooldown", "provider_account", fmt.Sprintf("%d", accountID), "", service.AuditDetail(detail))
		}
	}
	if denyNoOrgScope(c) {
		errorResp(c, http.StatusNotFound, ErrNotFound, "not found")
		return
	}
	if h.accountRepo == nil {
		auditFailure("plan_pool_unavailable", nil)
		errorResp(c, http.StatusServiceUnavailable, "plan_pool_unavailable", "plan pool store not wired")
		return
	}
	providers, err := h.repo.List(c.Request.Context(), GetOrgID(c))
	if err != nil {
		auditFailure("internal_error", err)
		internalErr(c, err, "load providers failed")
		return
	}
	var pool *model.Provider
	for i := range providers {
		if providers[i].Name == providerName {
			pool = &providers[i]
			break
		}
	}
	if pool == nil {
		auditFailure("provider_not_found", nil)
		errorResp(c, http.StatusNotFound, ErrNotFound, "provider not found")
		return
	}
	a, err := h.accountRepo.GetByID(c.Request.Context(), pool.ID, accountID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			auditFailure("account_not_found", nil)
			errorResp(c, http.StatusNotFound, ErrAccountNotFound, "account not found")
			return
		}
		auditFailure("internal_error", err)
		internalErr(c, err, "load account failed")
		return
	}
	h.clearAccountState(c.Request.Context(), pool, a)
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "provider:account:reset-cooldown", "provider_account", fmt.Sprintf("%d", a.ID), a.Name,
			service.AuditDetail(map[string]any{"provider_id": pool.ID, "provider": pool.Name, "account_id": a.ID, "class": a.CooldownReason, "via": "circuit_reset"}))
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"reset": true, "provider": pool.Name, "account_id": a.ID}})
}
