package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/crosslink/internal/provider"
)

type stubLoader []ruleView

func (s stubLoader) ListEnabled(context.Context) ([]ruleView, error) { return s, nil }

type flakyLoader struct {
	rules []ruleView
	fail  bool
}

func (f *flakyLoader) ListEnabled(context.Context) ([]ruleView, error) {
	if f.fail {
		return nil, errors.New("db down")
	}
	return f.rules, nil
}

func ptrS(s string) *string { return &s }

func TestClassify_PersistentByCode_ScopeFromRule(t *testing.T) {
	c := NewErrorClassifier(stubLoader{
		{MatchField: "code", Pattern: "insufficient_quota", ProviderType: ptrS("openai_compatible"), Classification: "quota", Scope: "account"},
	}, time.Hour)
	got := c.Classify("openai_compatible", &provider.ProviderError{StatusCode: 429, Code: "insufficient_quota"})
	if !got.Persistent || got.ErrorType != provider.ErrorQuota || got.Scope != "account" {
		t.Fatalf("unexpected: %+v", got)
	}
}

func TestClassify_ModelDeprecated_ScopeModel(t *testing.T) {
	c := NewErrorClassifier(stubLoader{
		{MatchField: "type", Pattern: "model_deprecated", ProviderType: ptrS("openai_compatible"), Classification: "quota", Scope: "model"},
	}, time.Hour)
	got := c.Classify("openai_compatible", &provider.ProviderError{StatusCode: 404, Type: "model_deprecated"})
	if !got.Persistent || got.Scope != "model" {
		t.Fatalf("unexpected: %+v", got)
	}
}

func TestClassify_NonProviderError_DefaultsTransient(t *testing.T) {
	c := NewErrorClassifier(stubLoader{
		{MatchField: "code", Pattern: "anything", Classification: "quota", Scope: "account"},
	}, time.Hour)
	got := c.Classify("openai_compatible", errors.New("some network error"))
	if got.Persistent {
		t.Fatal("non-*ProviderError must be transient")
	}
}

func TestClassify_ProviderTypeFilter(t *testing.T) {
	c := NewErrorClassifier(stubLoader{
		{MatchField: "code", Pattern: "x", ProviderType: ptrS("anthropic"), Classification: "quota", Scope: "account"},
	}, time.Hour)
	got := c.Classify("openai_compatible", &provider.ProviderError{Code: "x"})
	if got.Persistent {
		t.Fatal("anthropic-scoped rule must not match an openai_compatible error")
	}
}

func TestClassify_ExactMatchNotSubstring(t *testing.T) {
	c := NewErrorClassifier(stubLoader{
		{MatchField: "code", Pattern: "quota", Classification: "quota", Scope: "account"},
	}, time.Hour)
	// code is matched exactly; "disk quota exceeded" must NOT match pattern "quota".
	got := c.Classify("openai_compatible", &provider.ProviderError{Code: "disk quota exceeded"})
	if got.Persistent {
		t.Fatal("code match must be exact, not substring")
	}
}

func TestClassify_TieBreak_SpecificBeforeGlobal(t *testing.T) {
	// Same priority: global status=402 (account) vs specific code=x (model).
	// Both match a 402 from openai with code=x. Specific must win → scope=model.
	c := NewErrorClassifier(stubLoader{
		{ID: 1, MatchField: "status", Pattern: "402", Classification: "quota", Scope: "account", Priority: 100},
		{ID: 2, MatchField: "code", Pattern: "x", ProviderType: ptrS("openai_compatible"), Classification: "quota", Scope: "model", Priority: 100},
	}, time.Hour)
	got := c.Classify("openai_compatible", &provider.ProviderError{StatusCode: 402, Code: "x"})
	if !got.Persistent || got.Scope != "model" {
		t.Fatalf("specific rule must win over global, got %+v", got)
	}
}

func TestClassify_TieBreak_AccountBeforeModel(t *testing.T) {
	// Same priority, both global: account scope should win over model scope.
	c := NewErrorClassifier(stubLoader{
		{ID: 1, MatchField: "status", Pattern: "402", Classification: "quota", Scope: "model", Priority: 100},
		{ID: 2, MatchField: "status", Pattern: "402", Classification: "quota", Scope: "account", Priority: 100},
	}, time.Hour)
	got := c.Classify("openai_compatible", &provider.ProviderError{StatusCode: 402})
	if !got.Persistent || got.Scope != "account" {
		t.Fatalf("account scope must win over model, got %+v", got)
	}
}

func TestClassify_LoadFailure_KeepsLastKnownGood(t *testing.T) {
	l := &flakyLoader{rules: []ruleView{{MatchField: "code", Pattern: "insufficient_quota", Classification: "quota", Scope: "account"}}}
	c := NewErrorClassifier(l, time.Hour) // initial load succeeds
	l.fail = true
	if err := c.load(context.Background()); err == nil {
		t.Fatal("expected load to fail")
	}
	got := c.Classify("openai_compatible", &provider.ProviderError{Code: "insufficient_quota"})
	if !got.Persistent {
		t.Fatal("last-known-good rules must be retained after a failed reload")
	}
}

// TestClassify_BuiltIn4xx_PersistentFailover（2026-11-10 容灾链断裂修复）：
// auth/not_found 与「点名了模型的 400」是「对本行确定失败、换行可能成功」——内建
// 判 Persistent 让引擎切下一家并一击开熔断；无需 quota 规则。rate_limit/server
// 与无类型错误保持非持久（瞬时/未知语义不变）。普通的 400 不在其中，见
// TestClassify_RequestRejection。
func TestClassify_BuiltIn4xx_PersistentFailover(t *testing.T) {
	c := NewErrorClassifier(stubLoader{}, time.Hour) // 无规则——纯内建判定
	auth := c.Classify("openai_compatible", &provider.ProviderError{StatusCode: 401, ErrorType: provider.ErrorAuth, Message: "invalid key"})
	if !auth.Persistent || auth.ErrorType != provider.ErrorAuth || auth.Scope != "account" {
		t.Fatalf("auth = %+v, want persistent/account (credential is provider-wide)", auth)
	}
	// An unknown model dressed as a 400: still the route's fault.
	bad := c.Classify("openai_compatible", &provider.ProviderError{StatusCode: 400, ErrorType: provider.ErrorBadRequest, Message: "invalid params, unknown model"})
	if !bad.Persistent || bad.ErrorType != provider.ErrorBadRequest || bad.Scope != "model" || bad.RequestRejection {
		t.Fatalf("unknown model as 400 = %+v, want persistent/model", bad)
	}
	nf := c.Classify("openai_compatible", &provider.ProviderError{StatusCode: 404, ErrorType: provider.ErrorNotFound})
	if !nf.Persistent || nf.Scope != "model" {
		t.Fatalf("not_found = %+v, want persistent/model", nf)
	}
	rl := c.Classify("openai_compatible", &provider.ProviderError{StatusCode: 429, ErrorType: provider.ErrorRateLimit})
	if rl.Persistent {
		t.Fatal("rate_limit must stay transient (retry-after semantics)")
	}
	srv := c.Classify("openai_compatible", &provider.ProviderError{StatusCode: 500, ErrorType: provider.ErrorServer})
	if srv.Persistent {
		t.Fatal("server error must stay transient")
	}
	untyped := c.Classify("openai_compatible", &provider.ProviderError{Code: "x"})
	if untyped.Persistent {
		t.Fatal("untyped ProviderError stays non-persistent")
	}
}

// TestClassify_RequestRejection：客户端自己造成的 4xx 是上游对「这个请求」的
// 裁决——不持久、不记健康、不走链。修复前任何 400 都判 Persistent：一个畸形
// 请求就让该模型的熔断器一击打开，下一个请求 503。
func TestClassify_RequestRejection(t *testing.T) {
	c := NewErrorClassifier(stubLoader{}, time.Hour)
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"400 on a parameter", provider.ErrorFromResponse(400, []byte(`{"error":{"message":"Invalid value for 'max_tokens'","type":"invalid_request_error","param":"max_tokens"}}`), nil)},
		{"413", provider.ErrorFromResponse(413, []byte(`{"error":{"message":"request body too large"}}`), nil)},
		{"404 for a response the request named", provider.ErrorFromResponse(404, []byte(`{"error":{"message":"Item not found","type":"invalid_request_error","code":"previous_response_not_found"}}`), nil)},
	} {
		got := c.Classify("openai_compatible", tc.err)
		if got.Persistent || !got.RequestRejection {
			t.Errorf("%s: = %+v, want a request rejection (not persistent)", tc.name, got)
		}
	}

	// An operator's rule still decides: it may name a 400 the operator knows
	// to be the route's fault, and it is honoured as before.
	ruled := NewErrorClassifier(stubLoader{
		{MatchField: "code", Pattern: "vendor_out_of_capacity", Classification: "quota", Scope: "account"},
	}, time.Hour)
	got := ruled.Classify("openai_compatible", provider.ErrorFromResponse(400, []byte(`{"error":{"message":"no capacity","code":"vendor_out_of_capacity"}}`), nil))
	if !got.Persistent || got.Scope != "account" || got.RequestRejection {
		t.Fatalf("a matching quota rule must win over the request reading: %+v", got)
	}
}
