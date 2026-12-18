package admin

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// reroute_internal（迁移 000141 §3.5）：动作本身合法，但只允许请求方向——
// response 方向的规则带这个动作必须被拒绝；both 允许（响应侧运行时降级 log）。
func TestGuardrailRerouteInternalActionValidation(t *testing.T) {
	env := newM3AEnv(t, false, 7)
	payload := func(direction string) map[string]any {
		return map[string]any{
			"name": "reroute 规则", "type": "keyword_filter", "direction": direction,
			"action": "reroute_internal", "config": map[string]any{"blocklist": []string{"danger"}},
		}
	}

	w := env.req(t, http.MethodPost, "/guardrails", payload("request"))
	require.Equal(t, 201, w.Code, w.Body.String())
	var created struct {
		Data struct{ Action string }
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))
	require.Equal(t, "reroute_internal", created.Data.Action)

	// both 允许：响应方向在运行时按 log 降级。
	w = env.req(t, http.MethodPost, "/guardrails", payload("both"))
	require.Equal(t, 201, w.Code, w.Body.String())

	// response 方向拒绝（create）。
	w = env.req(t, http.MethodPost, "/guardrails", payload("response"))
	require.Equal(t, 400, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "invalid_action")
	require.Contains(t, w.Body.String(), "reroute_internal applies to the request direction only")

	// 把已有的 request 规则改成 response 拒绝（update 合并状态校验）。
	w = env.req(t, http.MethodPut, "/guardrails/1", map[string]any{"direction": "response"})
	require.Equal(t, 400, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "reroute_internal applies to the request direction only")

	// 给 response 规则换上 reroute_internal 同样拒绝。
	w = env.req(t, http.MethodPost, "/guardrails", map[string]any{
		"name": "resp log", "type": "keyword_filter", "direction": "response",
		"action": "log", "config": map[string]any{"blocklist": []string{"danger"}},
	})
	require.Equal(t, 201, w.Code, w.Body.String())
	w = env.req(t, http.MethodPut, "/guardrails/3", map[string]any{"action": "reroute_internal"})
	require.Equal(t, 400, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "reroute_internal applies to the request direction only")

	// 改回普通动作仍允许。
	w = env.req(t, http.MethodPut, "/guardrails/1", map[string]any{"action": "block"})
	require.Equal(t, 200, w.Code, w.Body.String())
}

// model_review 类型自己的动作收口（validateReviewRule）同样放行 reroute_internal：
// 服务层在审核 unsafe 时按 block 同款条件改钉自有算力。
func TestGuardrailModelReviewRerouteInternalAllowed(t *testing.T) {
	env := newM3AEnv(t, false, 7)
	require.NoError(t, env.db.Exec(`CREATE TABLE review_services (id INTEGER PRIMARY KEY, org_id INTEGER, name TEXT, kind TEXT, provider_model_id INTEGER, endpoint TEXT, credential TEXT, model_version TEXT, threshold REAL, timeout_ms INTEGER)`).Error)
	// env 的组织是 7：Create 会把规则归到 org 7，审核服务必须同组织。
	require.NoError(t, env.db.Exec("INSERT INTO review_services (id, org_id, name, kind, timeout_ms) VALUES (5, 7, 'svc', 'local', 1000)").Error)

	create := map[string]any{
		"name": "审核 reroute", "type": "model_review", "direction": "request",
		"action": "reroute_internal", "config": map[string]any{"service_id": 5, "incomplete": "allow_alert"},
	}
	w := env.req(t, http.MethodPost, "/guardrails", create)
	require.Equal(t, 201, w.Code, w.Body.String())

	// response 方向的 model_review 规则仍被类型校验拒绝。
	w = env.req(t, http.MethodPost, "/guardrails", map[string]any{
		"name": "审核 resp", "type": "model_review", "direction": "response",
		"action": "reroute_internal", "config": map[string]any{"service_id": 5, "incomplete": "allow_alert"},
	})
	require.Equal(t, 400, w.Code, w.Body.String())
}

// 规则测试按动作报告结论：reroute_internal 规则命中时结论是「改走自有算力」——
// 不拦截，也不带引擎顺手遮盖出来的脱敏文本（线上路径不用它）；没命中照常是未命中。
func TestGuardrailTestReportsReroute(t *testing.T) {
	env := newM3AEnv(t, false, 7)
	// 测试路由不在这个夹具的默认路由里：在第一个请求之前挂上。
	env.router.POST("/guardrails/:id/test", NewGuardrailHandler(env.db, env.svcA, nil).Test)
	w := env.req(t, http.MethodPost, "/guardrails", map[string]any{
		"name": "reroute", "type": "keyword_filter", "direction": "request",
		"action": "reroute_internal", "config": map[string]any{"blocklist": []string{"身份证"}},
	})
	require.Equal(t, 201, w.Code, w.Body.String())

	test := func(text string) map[string]any {
		w := env.req(t, http.MethodPost, "/guardrails/1/test", map[string]any{"text": text})
		require.Equal(t, 200, w.Code, w.Body.String())
		var resp struct {
			Data map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		return resp.Data
	}

	hit := test("我的身份证号是 110101")
	require.False(t, hit["blocked"].(bool), "a reroute rule does not block: %v", hit)
	require.Equal(t, "reroute_internal", hit["action"])
	require.Empty(t, hit["masked_content"], "the gateway never masks on a reroute: %v", hit)
	decision, ok := hit["reroute_internal"].(map[string]any)
	require.True(t, ok, "the decision names the rule and the zone: %v", hit)
	require.Equal(t, "internal_owned", decision["zone"])
	require.Equal(t, "reroute", decision["rule_name"])

	miss := test("一句无关的话")
	require.False(t, miss["blocked"].(bool))
	require.NotContains(t, miss, "reroute_internal")
}
