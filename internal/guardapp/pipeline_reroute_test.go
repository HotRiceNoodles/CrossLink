package guardapp

import (
	"testing"

	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/model"
)

// reroute_internal 在旁路里没有可执行语义：影子降级为 log（Pass 判定），
// 事件归因逐规则同步降级，绝不落进 would_block。
func TestBypassActionRerouteInternalDegradesToLog(t *testing.T) {
	if got := bypassAction(&guardrail.CheckResponse{RerouteInternal: &guardrail.RerouteDecision{RuleID: 1, RuleName: "r", Zone: "internal_owned"}}); got != "log" {
		t.Fatalf("reroute-only pass action = %q, want log", got)
	}
	if got := bypassAction(&guardrail.CheckResponse{Action: "log", RerouteInternal: &guardrail.RerouteDecision{RuleID: 1}}); got != "log" {
		t.Fatalf("reroute beside log action = %q, want log", got)
	}
	if got := bypassAction(nil); got != "pass" {
		t.Fatalf("nil response action = %q, want pass", got)
	}
	// 阻断照旧：reroute 决策不得改变 would_block 映射。
	if got := bypassAction(&guardrail.CheckResponse{Blocked: true, RerouteInternal: &guardrail.RerouteDecision{RuleID: 1}}); got != "would_block" {
		t.Fatalf("blocked action = %q, want would_block", got)
	}
	if got := bypassRuleAction("reroute_internal"); got != "log" {
		t.Fatalf("bypassRuleAction(reroute_internal) = %q, want log", got)
	}
	if got := bypassRuleAction("block"); got != "would_block" {
		t.Fatalf("bypassRuleAction(block) = %q, want would_block", got)
	}
	// 判定：reroute 命中是 pass，不是 would_block。
	res := &guardrail.CheckResponse{Matched: []guardrail.MatchedRule{{RuleID: 1, Version: 1, Action: "reroute_internal"}}, RerouteInternal: &guardrail.RerouteDecision{RuleID: 1}}
	if got := VerdictFromCheck(res, nil); got != model.GuardVerdictPass {
		t.Fatalf("verdict = %q, want pass", got)
	}
}
