package model

import (
	"time"

	"gorm.io/gorm"
)

const (
	RoleAdmin    = "admin"
	RoleMember   = "member"
	RoleViewer   = "viewer"
	RoleOrgAdmin = "org_admin"
	// RoleSummaryViewer reads an organization's aggregates — statistics, trends,
	// distributions, DataLens reports — and none of its rows: the role handed to
	// whoever is shown summaries only (a regulator, a peer department, a report).
	RoleSummaryViewer = "summary_viewer"
)

// ValidActions is the canonical set of permission actions.
var ValidActions = map[string]bool{
	"provider:list":       true,
	"provider:create":     true,
	"provider:update":     true,
	"provider:delete":     true,
	"provider:test":       true,
	"model:list":          true,
	"model:create":        true,
	"model:update":        true,
	"model:delete":        true,
	"key:list":            true,
	"key:create":          true,
	"key:update":          true,
	"key:delete":          true,
	"key:regenerate":      true,
	"key:import":          true,
	"key:rotate":          true,
	"key:hashes":          true,
	"team:list":           true,
	"team:create":         true,
	"team:update":         true,
	"team:delete":         true,
	"team:manage_members": true,
	"user:list":           true,
	"user:create":         true,
	"user:update":         true,
	"user:delete":         true,
	"usage:list":          true,
	"usage:detail":        true,
	"usage:export":        true,
	"usage:stats":         true,
	"routing:stats":       true,
	"system:view":         true,
	"system:update":       true,
	"debug:list":          true,
	"debug:clear":         true,
	"budget:manage":       true,
	"budget:read":         true,
	"health:read":         true,
	"pat:manage":          true,
	"guardrail:list":      true,
	"guardrail:create":    true,
	"guardrail:update":    true,
	"guardrail:delete":    true,
	"guardrail:test":      true,
	// crosslink-guard 管理动作位（旁路检测服务专属；网关路由不引用，
	// 对网关部署无授权面影响）。
	"guard:token_manage":          true,
	"guard:event_view":            true,
	"secret:test":                 true,
	"secret:manage":               true,
	"audit:list":                  true,
	"audit:export":                true,
	"playground:use":              true,
	"insight:manage":              true,
	"guardrail_alert:list":        true,
	"guardrail_alert:create":      true,
	"guardrail_alert:update":      true,
	"guardrail_alert:delete":      true,
	"guardrail_alert:logs":        true,
	"provider_guard_alert:list":   true,
	"provider_guard_alert:create": true,
	"provider_guard_alert:update": true,
	"provider_guard_alert:delete": true,
	"system:password":             true,
	"license:view":                true,
	"license:manage":              true,
	"agent_shield:view":           true,
	"agent_shield:manage":         true,
	"fingerprint:list":            true,
	"fingerprint:view":            true,
	"fingerprint:manage":          true,
	// RAG 知识库投毒防御台账(M4):视图为 Pro 档路由引用,审批/重扫为
	// Enterprise 档——动作位在社区注册,商业路由引用(与 fingerprint 同模式)。
	"rag:view":   true,
	"rag:manage": true,
	// 实体行为基线防护台账(M2,冻结 v4.0 D4):台账 CRUD 是社区机制,路由在本仓
	// app.go;tier 定档 Pro(tier_actions.proExtraActions),社区档 403。
	"behavior:view":   true,
	"behavior:manage": true,
	// 护栏误报仲裁(自适应调参 M1,规划 v1.7 D16):裁决端点在商业 overlay,
	// 动作位定档 Pro、路由闭包收紧(与 rag/behavior 同模式)。
	"guardrail:arbitrate": true,
	// 调参候选人工确认(自适应调参 M2,D16):与仲裁职责分离。
	"guardrail:tuning_confirm": true,
	"mcp:list":                 true,
	"mcp:view":                 true,
	"mcp:create":               true,
	"mcp:update":               true,
	"mcp:delete":               true,
	"mcp:permission":           true,
	"mcp:logs":                 true,
	"mcp:stats":                true,
	"org:list":                 true,
	"org:create":               true,
	"org:update":               true,
	"org:delete":               true,
	"org:manage_members":       true,
	"org:view_billing":         true,
	"org:manage_billing":       true,
	"role:list":                true,
	"role:create":              true,
	"role:update":              true,
	"role:delete":              true,
	"project:list":             true,
	"project:create":           true,
	"project:update":           true,
	"project:delete":           true,
	"application:list":         true,
	"application:create":       true,
	"application:update":       true,
	"application:delete":       true,
	"cost_center:list":         true,
	"cost_center:create":       true,
	"cost_center:update":       true,
	"cost_center:delete":       true,
	"key_request:create":       true,
	"key_request:review":       true,
	"pricing:manage":           true,
	// 账务：利润看板、月度账单、供应商账单对账（第 2 波次第 2 段）。三个都是 Pro 档，
	// 表在社区链、接口在商业 overlay。
	"billing:profit":              true,
	"billing:statement":           true,
	"billing:reconcile":           true,
	"datalens:view":               true,
	"datalens:create":             true,
	"datalens:update":             true,
	"datalens:delete":             true,
	"datalens:export":             true,
	"datalens:schedule":           true,
	"datalens:manage_aggregation": true,
	"error_rule:list":             true,
	"error_rule:create":           true,
	"error_rule:update":           true,
	"error_rule:delete":           true,
	"capability:list":             true,
	"capability:create":           true,
	"capability:update":           true,
	"capability:delete":           true,
	// 规则路由（第 3 波次）：读一个动作位、写一个动作位。求值在社区链，
	// 管理接口在商业 overlay，Pro 档放行。
	"routing_rule:list":   true,
	"routing_rule:manage": true,
	// 算力资源池纳管（第 4 波次）：看一个动作位、管一个动作位。表在社区链
	// （迁移 000143），发现、登记与接口在商业 overlay，Pro 档放行。
	"compute_pool:list":   true,
	"compute_pool:manage": true,
	// 路由决策模型（第 4 波次）：读一个动作位（分类器、样本、评测报告）、
	// 写一个动作位。label 条件与引擎钩子在社区链（迁移 000144），分类服务、
	// 采样与接口在商业 overlay，Pro 档放行。
	"routing_classifier:list":   true,
	"routing_classifier:manage": true,
	"template:list":             true,
	"template:create":           true,
	"template:update":           true,
	"template:delete":           true,
	// 内容合规（商业版 content_compliance 引擎 + 事件复核）
	"compliance:policy": true,
	"compliance:check":  true,
	"compliance:logs":   true,
	"compliance:review": true,
	// Agent 工具集画像与变化告警（Pro 及以上；路由与 tier_actions 已注册）
	"toolset:list":         true,
	"toolset_alert:list":   true,
	"toolset_alert:create": true,
	"toolset_alert:update": true,
	"toolset_alert:delete": true,
}

// AdminRequiredActions are actions that must always remain on the admin role.
var AdminRequiredActions = map[string]bool{
	"user:list":     true,
	"user:create":   true,
	"user:update":   true,
	"user:delete":   true,
	"system:view":   true,
	"system:update": true,
}

// AdminExclusiveActions are actions that ONLY the admin (super admin) role can have.
// Unlike AdminRequiredActions (which also includes user:* for org_admin),
// these represent system-level control that must never be delegated.
//
// The list is enforced when a role is written (RoleRepo) AND on every request
// (middleware.RequireAction), so a grant that predates an entry — or was
// inserted directly — stops working as soon as it is listed here.
var AdminExclusiveActions = map[string]bool{
	"system:view":       true,
	"system:update":     true,
	"error_rule:list":   true,
	"error_rule:create": true,
	"error_rule:update": true,
	"error_rule:delete": true,
	"template:list":     true,
	"template:create":   true,
	"template:update":   true,
	"template:delete":   true,
	"pat:manage":        true,
	// The debug surface records cross-tenant plaintext prompts and its config
	// switch is instance-wide (audit #14).
	"debug:list":  true,
	"debug:clear": true,
}

// AggregateActions read sums over usage rows — statistics, trends,
// distributions, DataLens reports, routing statistics — where usage:list reads
// the rows themselves. A route gated by one of them is an aggregate route.
var AggregateActions = map[string]bool{
	"usage:stats":   true,
	"datalens:view": true,
	"routing:stats": true,
}

// ReadsAggregatesOnly reports whether a caller reads aggregates and no rows:
// it holds one of the AggregateActions and not usage:list. Such a caller reads
// the whole organization on an aggregate route — the line the built-in
// summary viewer has always had, drawn by what a role holds rather than by
// its name (middleware.NoteAggregateRoute).
func ReadsAggregatesOnly(has func(action string) bool) bool {
	if has("usage:list") {
		return false
	}
	for action := range AggregateActions {
		if has(action) {
			return true
		}
	}
	return false
}

func IsValidAction(action string) bool {
	return ValidActions[action]
}

type Role struct {
	ID          int64          `gorm:"primaryKey" json:"id"`
	Name        string         `gorm:"size:32;uniqueIndex;not null" json:"name"`
	DisplayName string         `gorm:"size:64;not null" json:"display_name"`
	IsSystem    bool           `gorm:"not null;default:false" json:"is_system"`
	OrgID       *int64         `gorm:"index" json:"org_id"`
	CreatedAt   time.Time      `gorm:"not null" json:"created_at"`
	DeletedAt   gorm.DeletedAt `json:"-" gorm:"index"`
}

func (Role) TableName() string { return "roles" }

type RolePermission struct {
	ID     int64  `gorm:"primaryKey" json:"id"`
	RoleID int64  `gorm:"not null;index" json:"role_id"`
	Action string `gorm:"size:64;not null" json:"action"`
}

func (RolePermission) TableName() string { return "role_permissions" }
