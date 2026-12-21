package app

import (
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/handler"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/redis/go-redis/v9"
)

// newGatewayProtocolHandlers 集中构造正式路由使用的协议处理器，便于验证启动接线。
func newGatewayProtocolHandlers(infra *Infrastructure, svcs *service.Services, guardrailSvc *guardrail.GuardrailService) (*handler.OpenAIHandler, *handler.AnthropicHandler) {
	// 增量中间件可能回退严格模式；处理器必须持有同一服务，才能完成响应审核。
	openai := handler.NewOpenAIHandler(infra.Resolver, svcs.UsageSvc, svcs.LatencySvc, nil, svcs.ActiveTracker, svcs.IdemCache, infra.RetryBudget, guardrailSvc)
	anthropic := handler.NewAnthropicHandler(infra.GatewaySvc, infra.Resolver, svcs.UsageSvc, svcs.IdemCache, guardrailSvc)
	return openai, anthropic
}

// newGatewayResponsesHandler 构造 /v1/responses 的处理器（上游原生支持时原样透传，
// 否则翻译为 chat completions）。带 previous_response_id 的续聊由会话亲和钉回首次
// 服务它的上游——状态在上游，换一家就接不上。
func newGatewayResponsesHandler(infra *Infrastructure, svcs *service.Services, guardrailSvc *guardrail.GuardrailService, rdb *redis.Client, ext *Extensions) *handler.ResponsesHandler {
	h := handler.NewResponsesHandler(infra.Resolver, svcs.UsageSvc, svcs.LatencySvc, router.NewSessionAffinity(rdb), svcs.ActiveTracker, svcs.IdemCache, infra.RetryBudget)
	h.SetGuardrailSvc(guardrailSvc)
	h.SetBudgetSvc(svcs.BudgetSvc)
	// The classifier too, as every other fallback-engine consumer gets it
	// (app.go, "NB1 chain"): without it an upstream's dead credential or
	// unknown model stops the chain at the first node.
	h.SetClassifier(infra.Classifier)
	h.SetGuardRDB(rdb)
	h.SetToolObserver(ext.ToolObserver)
	return h
}
