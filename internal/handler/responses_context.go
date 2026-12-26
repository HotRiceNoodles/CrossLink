package handler

import (
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
)

// responsesMaxContextKey is where the context window of the primary route is
// kept from routing until the usage row is written.
const responsesMaxContextKey = "responses_max_context"

// responsesContextAnalysis is a /v1/responses usage row's five-bucket context
// analysis, as the chat and messages handlers file theirs: what the request
// carried as system, history, question, tools and tool output, and — when the
// upstream reported its own input count — one observation for the calibration
// of the token estimate.
//
// A continuation (previous_response_id) is left unanalyzed. Most of its
// context is state the upstream stored and the request only refers to, which
// the gateway cannot read: an estimate of the rest would understate the
// context, and would teach the calibration a wrong ratio. Unanalyzed rows are
// what the context statistics already leave out, as they do cache hits.
func (h *ResponsesHandler) responsesContextAnalysis(c *gin.Context, req *domain.ResponsesRequest, route *router.RouteResult, inputTokens int, inputFromUpstream bool) *contextAnalysisResult {
	if req.PreviousResponseID != "" {
		return nil
	}
	stashed, _ := c.Get(responsesMaxContextKey)
	maxContext, _ := stashed.(*int)
	maxTokens := 0
	if req.MaxOutputTokens != nil {
		maxTokens = *req.MaxOutputTokens
	}
	return BuildContextAnalysisResult(contextAnalysisInput{
		responsesReq:   req,
		maxContext:     maxContext,
		maxTokens:      maxTokens,
		modelUsed:      route.ProviderModel,
		observeFn:      calibrationObserveOf(h.calibration),
		factorFn:       calibrationFactorOf(h.calibration),
		inputFromUpstr: inputFromUpstream,
		inputTokens:    inputTokens,
	})
}
