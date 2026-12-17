package license

import (
	"testing"

	"github.com/crosslink/internal/model"
)

// TestCommunityTierIncludesTemplateActions: prompt templates are a community-core
// feature (assembly engine + CRUD). Their actions MUST be in the community tier
// allowlist, else EffectiveActions filters them out and the admin frontend never
// receives template:list → the "Prompt Templates" menu is hidden in community.
func TestCommunityTierIncludesTemplateActions(t *testing.T) {
	for _, a := range []string{"template:list", "template:create", "template:update", "template:delete"} {
		if !TierActionSet[TierCommunity][a] {
			t.Errorf("community tier must allow %s (otherwise the templates menu is hidden)", a)
		}
	}
}

// TestScopedPATActionsRegistered: budget:read/health:read/pat:manage must be in
// all three registration tables (ValidActions, AdminExclusiveActions where
// applicable, and communityActions) — missing communityActions silently filters
// them out of EffectiveActions on Community tier (admin has permission but 403).
func TestScopedPATActionsRegistered(t *testing.T) {
	scopedPATActions := []string{"budget:read", "health:read", "pat:manage"}

	for _, a := range scopedPATActions {
		if !model.ValidActions[a] {
			t.Errorf("model.ValidActions must include %s", a)
		}
		if !communityActions[a] {
			t.Errorf("communityActions must include %s (otherwise Community tier 403s)", a)
		}
		if !TierActionSet[TierCommunity][a] {
			t.Errorf("community tier must allow %s", a)
		}
	}

	if !model.AdminExclusiveActions["pat:manage"] {
		t.Error("pat:manage must be admin-exclusive")
	}
	for _, a := range []string{"budget:read", "health:read"} {
		if model.AdminExclusiveActions[a] {
			t.Errorf("%s must NOT be admin-exclusive", a)
		}
	}
}

// TestPlaygroundActionCommunity: playground:use powers the Playground page
// (sidebar + route guard + /admin/api/playground/* routes). It must be in
// communityActions, else Community tier 403s and the playground menu is hidden.
func TestPlaygroundActionCommunity(t *testing.T) {
	if !model.ValidActions["playground:use"] {
		t.Error("model.ValidActions must include playground:use")
	}
	if !communityActions["playground:use"] {
		t.Error("communityActions must include playground:use (otherwise Community tier 403s)")
	}
	if !TierActionSet[TierCommunity]["playground:use"] {
		t.Error("community tier must allow playground:use")
	}
	if !TierActionSet[TierPro]["playground:use"] {
		t.Error("pro tier must allow playground:use")
	}
}

// TestSystemSettingsActionsCommunity: system:view/system:update power the
// Settings page (sidebar + route guard) and the dedicated /system/content-log
// endpoint. They must be in communityActions, else Community tier 403s and the
// settings menu is hidden entirely.
func TestSystemSettingsActionsCommunity(t *testing.T) {
	for _, a := range []string{"system:view", "system:update"} {
		if !model.ValidActions[a] {
			t.Errorf("model.ValidActions must include %s", a)
		}
		if !model.AdminExclusiveActions[a] {
			t.Errorf("AdminExclusiveActions must include %s", a)
		}
		if !model.AdminRequiredActions[a] {
			t.Errorf("AdminRequiredActions must include %s", a)
		}
		if !communityActions[a] {
			t.Errorf("communityActions must include %s (otherwise Community tier 403s)", a)
		}
		if !TierActionSet[TierCommunity][a] {
			t.Errorf("community tier must allow %s", a)
		}
		if !TierActionSet[TierPro][a] {
			t.Errorf("pro tier must allow %s", a)
		}
	}
}

// TestAuditActionsProTier: audit:list/audit:export 自 Enterprise 下放至 Pro
// （产品决策 2026-11-12）。Pro 的动作集必须包含二者，否则 RequireAction 层
// 在 Pro 部署把审计中心 403（菜单由前端 ROUTE_TIER 同步放行）。
func TestAuditActionsProTier(t *testing.T) {
	for _, a := range []string{"audit:list", "audit:export"} {
		if !proExtraActions[a] {
			t.Errorf("proExtraActions must include %s (audit center is Pro+ since 2026-11-12)", a)
		}
		if enterpriseExtraActions[a] {
			t.Errorf("enterpriseExtraActions must NOT include %s (moved to Pro)", a)
		}
		if !TierActionSet[TierPro][a] {
			t.Errorf("pro tier must allow %s", a)
		}
	}
}

// TestGovernanceActionsEnterpriseTier：项目、应用、成本中心的 12 个动作，加上 Key 申领的
// 两个（申请、审批；申领出来的 Key 归在项目下）只开在 Enterprise。project:list 同时是
// 「给 Key 标注项目」的前置（KeyHandler 内联判断），低档位必须保持关闭，否则标注会绕过档位。
func TestGovernanceActionsEnterpriseTier(t *testing.T) {
	actions := []string{"key_request:create", "key_request:review"}
	for _, noun := range []string{"project", "application", "cost_center"} {
		for _, verb := range []string{"list", "create", "update", "delete"} {
			actions = append(actions, noun+":"+verb)
		}
	}
	for _, action := range actions {
		if !enterpriseExtraActions[action] || !TierActionSet[TierEnterprise][action] {
			t.Errorf("Enterprise must allow %s", action)
		}
		if TierActionSet[TierCommunity][action] || TierActionSet[TierPro][action] {
			t.Errorf("%s must stay closed below Enterprise", action)
		}
	}
}

// TestTierActionsMatchValidActions guards against drift between tier_actions
// and model.ValidActions: every action registered in any tier must exist in
// model.ValidActions (otherwise RoleRepo rejects it on custom roles and
// Bootstrap's admin permission sync diverges from migrations), and vice versa.
func TestTierActionsMatchValidActions(t *testing.T) {
	ent := TierActionSet[TierEnterprise]
	for a := range ent {
		if !model.ValidActions[a] {
			t.Errorf("tier action %q is missing from model.ValidActions", a)
		}
	}
	for a := range model.ValidActions {
		if !ent[a] {
			t.Errorf("model.ValidActions action %q is missing from TierActionSet[TierEnterprise]", a)
		}
	}
}
