package guardrail

// reroute_internal（迁移 000141，docs/design/routing-rules-and-channel-
// strategies.md §3.5）：命中后不拦截，把请求钉到自有算力。这里验证 Check
// 的组合语义：决策只记第一条、阻断优先、影子/响应方向降级为 log、与 mask
// 可共存，以及流式引擎在响应方向把它当 log。

import (
	"context"
	"testing"
	"time"

	"gorm.io/datatypes"
)

func rerouteCheckService(t *testing.T, rules ...GuardrailRule) *GuardrailService {
	t.Helper()
	s := NewGuardrailService(nil, nil)
	s.SetEnabled(true)
	s.loadedAt = time.Now()
	s.modelCfgs["test"] = modelCfgEntry{loaded: time.Now()}
	s.rules = rules
	return s
}

func rerouteServiceRule(id int64, name, direction, severity string) GuardrailRule {
	return GuardrailRule{
		ID: id, Version: 1, Enabled: true, Name: name,
		Type: "keyword_filter", Direction: direction, Severity: severity,
		Action: "reroute_internal", Config: datatypes.JSON(`{"blocklist":["danger"]}`),
	}
}

func checkContent(t *testing.T, s *GuardrailService, direction Direction) *CheckResponse {
	t.Helper()
	res, err := s.Check(context.Background(), &CheckRequest{
		Content: "danger ahead", Direction: direction, Model: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestCheckRerouteInternalCarriesDecision(t *testing.T) {
	s := rerouteCheckService(t, rerouteServiceRule(3, "reroute-keyword", "request", "high"))
	res := checkContent(t, s, DirectionRequest)
	if res.Blocked {
		t.Fatalf("reroute hit must not block: %+v", res)
	}
	if res.RerouteInternal == nil {
		t.Fatalf("missing reroute decision: %+v", res)
	}
	if res.RerouteInternal.RuleID != 3 || res.RerouteInternal.RuleName != "reroute-keyword" || res.RerouteInternal.Zone != "internal_owned" {
		t.Fatalf("decision = %+v", res.RerouteInternal)
	}
	found := false
	for _, m := range res.Matched {
		if m.RuleID == 3 && m.Action == "reroute_internal" {
			found = true
		}
	}
	if !found {
		t.Fatalf("matched missing reroute attribution: %+v", res.Matched)
	}
}

func TestCheckRerouteKeepsFirstDecision(t *testing.T) {
	s := rerouteCheckService(t,
		rerouteServiceRule(1, "first", "request", "high"),
		rerouteServiceRule(2, "second", "request", "low"))
	res := checkContent(t, s, DirectionRequest)
	if res.Blocked || res.RerouteInternal == nil {
		t.Fatalf("blocked=%v decision=%+v", res.Blocked, res.RerouteInternal)
	}
	if res.RerouteInternal.RuleID != 1 || res.RerouteInternal.RuleName != "first" {
		t.Fatalf("first decision not kept: %+v", res.RerouteInternal)
	}
}

func TestCheckBlockOverridesReroute(t *testing.T) {
	block := GuardrailRule{
		ID: 2, Version: 1, Enabled: true, Name: "blocker",
		Type: "keyword_filter", Direction: "request", Severity: "low",
		Action: "block", Config: datatypes.JSON(`{"blocklist":["danger"]}`),
	}
	s := rerouteCheckService(t, rerouteServiceRule(1, "reroute-keyword", "request", "high"), block)
	res := checkContent(t, s, DirectionRequest)
	if !res.Blocked || res.Action != "block" {
		t.Fatalf("block must win: blocked=%v action=%q", res.Blocked, res.Action)
	}
	if res.RerouteInternal != nil {
		t.Fatalf("blocked response must not carry a reroute: %+v", res.RerouteInternal)
	}
}

func TestCheckRerouteCoexistsWithMask(t *testing.T) {
	mask := GuardrailRule{
		ID: 2, Version: 1, Enabled: true, Name: "masker",
		Type: "keyword_filter", Direction: "request", Severity: "low",
		Action: "mask", Config: datatypes.JSON(`{"blocklist":["danger"]}`),
	}
	s := rerouteCheckService(t, rerouteServiceRule(1, "reroute-keyword", "request", "high"), mask)
	res := checkContent(t, s, DirectionRequest)
	if res.Blocked || res.Action != "mask" || res.MaskedContent == "" {
		t.Fatalf("mask must still apply: %+v", res)
	}
	if res.RerouteInternal == nil || res.RerouteInternal.RuleID != 1 {
		t.Fatalf("reroute decision lost beside mask: %+v", res.RerouteInternal)
	}
}

func TestCheckRerouteLogOnlyDegradesToLog(t *testing.T) {
	s := rerouteCheckService(t, rerouteServiceRule(1, "reroute-keyword", "request", "high"))
	s.SetLogOnly(true)
	res := checkContent(t, s, DirectionRequest)
	if res.Blocked || res.Action != "log" || res.RuleName != "reroute-keyword" {
		t.Fatalf("shadow mode must degrade to log: %+v", res)
	}
	if res.RerouteInternal != nil {
		t.Fatalf("shadow mode must not pin: %+v", res.RerouteInternal)
	}
}

func TestCheckRerouteResponseDirectionDegradesToLog(t *testing.T) {
	// both 方向规则在响应侧按 log：响应已回来，改不了路由。
	s := rerouteCheckService(t, rerouteServiceRule(1, "reroute-keyword", "both", "high"))
	res := checkContent(t, s, DirectionResponse)
	if res.Blocked || res.Action != "log" {
		t.Fatalf("response side must degrade to log: %+v", res)
	}
	if res.RerouteInternal != nil {
		t.Fatalf("response side must not carry a decision: %+v", res.RerouteInternal)
	}
}

// 流式引擎只评响应方向：both 的 reroute 规则在 ResponseStream 里必须当作
// log——命中只产生事件，不持留 release、不阻断。
func TestResponseStreamRerouteDegradesToLog(t *testing.T) {
	s := rerouteCheckService(t, rerouteServiceRule(1, "reroute-keyword", "both", "high"))
	events := make(chan GuardrailEvent, 4)
	s.AddHandler(func(_ context.Context, event GuardrailEvent) { events <- event })
	stream, err := s.NewResponseStream(context.Background(), CheckRequest{Model: "test", OrgID: 7})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	release, blocked, err := stream.Push(context.Background(), StreamFragment{Key: "content", Text: "SECRET danger", Final: true})
	if err != nil {
		t.Fatal(err)
	}
	if blocked != nil {
		t.Fatalf("reroute rule must not block the stream: %+v", blocked)
	}
	if release != len("SECRET danger") {
		t.Fatalf("reroute rule held the release at %d", release)
	}
	select {
	case event := <-events:
		if event.Action != "log" {
			t.Fatalf("stream event action = %q, want log", event.Action)
		}
	case <-time.After(time.Second):
		t.Fatal("no audit event for the reroute hit")
	}
}
