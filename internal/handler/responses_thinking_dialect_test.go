package handler

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	routerpkg "github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

// 模型映射的 thinking_dialect 在 responses-3B(翻译路径)上同样生效:两个闭包
// 与 messages / chat 路径调的是同一个 service.ApplyRouteRequestOverrides。
// responses 入站不带 thinking 参数,这里验证的是管理员的 enable_thinking
// 覆盖按方言出站——信封上盖了方言、开关在信封上。

// newResponsesDialectResolver builds a resolver whose one mapping declares a
// thinking dialect on an OpenAI-wire adapter (newImageTestResolverWithProvider
// leaves the adapter type empty, and the dialect only renders where the
// shared OpenAI marshaler is used).
func newResponsesDialectResolver(t *testing.T, extraCfg string, prov provider.Provider) *routerpkg.Resolver {
	t.Helper()
	reg := provider.NewRegistry()
	reg.Register("resp-dialect", prov)
	repo := &stubProviderModelRepo{data: map[string][]model.ProviderModel{
		"test-model": {{
			ID:            1,
			ProviderModel: "ds-1",
			Weight:        1,
			Status:        1,
			ExtraConfig:   datatypes.JSON(extraCfg),
			Provider:      model.Provider{ID: 1, Name: "resp-dialect", Status: 1, AdapterType: "openai_compatible"},
		}},
	}}
	return routerpkg.NewResolver(reg, repo, provider.NewHealthTracker(),
		map[routerpkg.StrategyName]routerpkg.RoutingStrategy{routerpkg.StrategyWeightedRandom: &routerpkg.WeightedRandomStrategy{}},
		nil, nil, nil, nil)
}

func TestResponses3B_AppliesThinkingDialect(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, _ := newUsageSvc(t) // logSuccess submits async — a nil svc panics in the goroutine
	p := &responses3BCapturingProvider{}
	h := NewResponsesHandler(
		newResponsesDialectResolver(t,
			`{"thinking_dialect":"chat_template_kwargs.thinking","request_overrides":{"enable_thinking":false}}`, p),
		svc, nil, nil, nil, nil, nil)
	w := doResponses3BRequest(t, h)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.NotNil(t, p.got, "3B provider was not called")
	require.NotNil(t, p.got.Extensions, "the dialect must create the envelope on the translated request")
	assert.Equal(t, "chat_template_kwargs.thinking", p.got.Extensions.ThinkingDialect)
	assert.Equal(t, json.RawMessage(`false`), p.got.Extensions.Params["dialect.enable_thinking"],
		"the admin's enable_thinking override rides the envelope in the route's dialect")
}
