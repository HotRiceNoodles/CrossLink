package admin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/internal/translator"
	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
)

const maxRequestBody = 10 << 20  // 10 MB
const maxTTSAudioSize = 25 << 20 // 25 MB — playground TTS buffers audio in memory

type PlaygroundHandler struct {
	resolver      *router.Resolver
	health        *provider.HealthTracker
	usageSvc      *service.UsageService
	latencySvc    *service.LatencyService
	activeTracker service.ProviderLoadTracker
	budget        *provider.RetryBudget
	guardrailSvc  *guardrail.GuardrailService
	taskSvc       *service.VideoTaskService
	classifier    *service.ErrorClassifier
}

func NewPlaygroundHandler(
	resolver *router.Resolver,
	usageSvc *service.UsageService,
	latencySvc *service.LatencyService,
	activeTracker service.ProviderLoadTracker,
	budget *provider.RetryBudget,
	guardrailSvc *guardrail.GuardrailService,
	taskSvc *service.VideoTaskService,
) *PlaygroundHandler {
	h := &PlaygroundHandler{
		resolver:      resolver,
		health:        resolver.Health(),
		usageSvc:      usageSvc,
		latencySvc:    latencySvc,
		activeTracker: activeTracker,
		budget:        budget,
		guardrailSvc:  guardrailSvc,
		taskSvc:       taskSvc,
	}
	return h
}

// SetClassifier injects the error classifier used by every fallback engine this
// handler creates（与 OpenAIHandler 同构）。漏注（2026-11-10 实测）会让确定性 4xx
// 按瞬时处理、不触发切换——试验场与网关同一执行语义的前提就是同样接线。
func (h *PlaygroundHandler) SetClassifier(c *service.ErrorClassifier) { h.classifier = c }

// newFallbackEngine 统一构造+接线：所有任务路径（chat/stream/image/tts/video/
// responses…）共用同一分类器，杜绝某条路径漏注导致容灾语义分叉。
func (h *PlaygroundHandler) newFallbackEngine(config router.FallbackConfig) *service.FallbackEngine {
	engine := service.NewFallbackEngine(h.health, config)
	engine.SetClassifier(h.classifier)
	return engine
}

type PlaygroundRequest struct {
	Model       string                 `json:"model"`
	Messages    []domain.OpenAIMessage `json:"messages"`
	MaxTokens   *int                   `json:"max_tokens,omitempty"`
	Temperature *float64               `json:"temperature,omitempty"`
	TopP        *float64               `json:"top_p,omitempty"`
	Stream      bool                   `json:"stream,omitempty"`
}

func bindPlaygroundRequest(c *gin.Context) (*PlaygroundRequest, bool) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxRequestBody))
	if err != nil {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "failed to read body")
		return nil, false
	}
	var req PlaygroundRequest
	if err := json.Unmarshal(body, &req); err != nil {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "invalid request")
		return nil, false
	}
	if req.Model == "" || len(req.Messages) == 0 {
		errorResp(c, http.StatusBadRequest, ErrModelRequired, "model and messages are required")
		return nil, false
	}
	if len(req.Messages) > 100 {
		errorResp(c, http.StatusBadRequest, ErrTooManyMessages, "too many messages (max 100)")
		return nil, false
	}
	return &req, true
}

// guardLastUserText extracts the last user message for context-aware
// response-direction guardrail checks (mirrors the proxy handler helper).
func guardLastUserText(messages []domain.OpenAIMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return domain.ContentText(messages[i].Content)
		}
	}
	return ""
}

func mapPlaygroundErrorStatus(err error) int {
	var pe *provider.ProviderError
	if errors.As(err, &pe) {
		switch pe.StatusCode {
		case http.StatusTooManyRequests, http.StatusBadRequest:
			return pe.StatusCode
		}
		// Another verdict on the request itself (413, 415) keeps its status too.
		if provider.RequestRejection(err) {
			return pe.StatusCode
		}
	}
	return http.StatusBadGateway
}

func safeProviderError(err error) string {
	var pe *provider.ProviderError
	if errors.As(err, &pe) {
		return pe.Message
	}
	return "upstream provider error"
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// playgroundFallback serializes the failover-chain execution for the console:
// switch count + per-row attempts (skipped/failed/served, latency, error class).
// 试验场直连 FallbackEngine（与生产网关同一执行语义），链路可见性由此透出——
// 否则用户无法从控制台判断「是否发生了路由切换」（2026-11-10 需求）。
func playgroundFallback(result *service.FallbackResult) gin.H {
	attempts := make([]gin.H, 0, len(result.Attempts))
	for _, a := range result.Attempts {
		row := gin.H{
			"provider": a.ProviderName,
			"model":    a.ProviderModel,
			"success":  a.Success,
			"skipped":  a.Skipped,
		}
		if a.LatencyMs > 0 || !a.Success {
			row["latency_ms"] = a.LatencyMs
		}
		if a.ErrorType != "" {
			row["error_type"] = string(a.ErrorType)
		}
		if a.Error != nil {
			row["error"] = truncateStr(a.Error.Error(), 200)
		}
		if a.UpstreamStatus > 0 {
			row["upstream_status"] = a.UpstreamStatus
		}
		if a.Persistent {
			row["persistent"] = true
		}
		attempts = append(attempts, row)
	}
	return gin.H{"count": result.FallbackCount, "attempts": attempts}
}

func (h *PlaygroundHandler) Chat(c *gin.Context) {
	req, ok := bindPlaygroundRequest(c)
	if !ok {
		return
	}

	orgID := c.GetInt64("org_id")
	routes, err := h.resolver.Resolve(c.Request.Context(), req.Model, orgID)
	if err != nil || len(routes) == 0 {
		slog.Error("playground: no route resolved", "model", req.Model, "error", err)
		errorResp(c, http.StatusNotFound, ErrNoRouteForModel, fmt.Sprintf("no available route for model: %s", req.Model))
		return
	}

	c.Set("model", req.Model)
	c.Set("stream", false)

	routes = service.ExpandFallbackRoutes(c.Request.Context(), h.resolver, routes, orgID)
	config := service.ResolveFallbackConfig(routes)
	engine := h.newFallbackEngine(config)

	openaiReq := &domain.OpenAIRequest{
		Model:       req.Model,
		Messages:    req.Messages,
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stream:      false,
	}

	start := time.Now()
	var totalRetries int
	result := engine.ExecuteNonStream(c.Request.Context(), routes,
		func(ctx context.Context, route *router.RouteResult) (any, error) {
			reqCopy := *openaiReq
			reqCopy.Model = route.ProviderModel
			pn := route.Provider.Name()
			if h.activeTracker != nil {
				h.activeTracker.Incr(ctx, pn)
			}
			retryCfg := route.RetryConfig
			if len(routes) > 1 {
				retryCfg.NumRetries = 0
			}
			var resp *domain.OpenAIResponse
			rr := provider.WithRetry(ctx, retryCfg, h.budget, func(attemptCtx context.Context) error {
				attemptCtx = upstream.WithProviderName(attemptCtx, route.Provider.Name())
				attemptCtx = upstream.WithProviderModel(attemptCtx, route.ProviderModel)
				attemptCtx = upstream.WithProviderBaseURL(attemptCtx, route.ProviderRow.BaseURL)
				var callErr error
				resp, callErr = route.Provider.Chat(attemptCtx, &reqCopy, route.ProviderRow.APIKey)
				return callErr
			})
			totalRetries += rr.RetriesUsed
			if h.activeTracker != nil {
				h.activeTracker.Decr(ctx, pn)
			}
			if rr.Err != nil {
				return nil, rr.Err
			}
			return resp, nil
		},
	)

	if result.FinalError != nil {
		slog.Error("playground: chat request failed", "model", req.Model, "error", result.FinalError)
		c.JSON(mapPlaygroundErrorStatus(result.FinalError), gin.H{"error": safeProviderError(result.FinalError)})
		return
	}

	resp, ok := result.Response.(*domain.OpenAIResponse)
	if !ok || resp == nil {
		slog.Error("playground: unexpected response type", "model", req.Model)
		errorResp(c, http.StatusBadGateway, ErrUnexpectedResponse, "unexpected response")
		return
	}

	latencyMs := time.Since(start).Milliseconds()
	pn := result.Route.ProviderRow.Name
	cacheRead, cacheCreation := promptCacheTokens(resp.Usage.PromptTokensDetails, resp.Usage.PromptCacheHitTokens, resp.Usage.CacheCreationTokens)
	// An answer the upstream reports no usage for is estimated, as the gateway's
	// chat handler estimates it, each side on its own: the input from the request,
	// the output from the answer. A row that reads like a measured zero would
	// bill a turn the upstream did run at nothing.
	inTok, outTok, estimated := resp.Usage.PromptTokens, resp.Usage.CompletionTokens, false
	if inTok == 0 && openaiReq.Messages != nil {
		inTok, estimated = service.EstimateChatInputTokens(openaiReq), true
	}
	if outTok == 0 {
		outTok, estimated = domain.EstimateOutputTokens(resp), true
	}
	// A pricing rule's context tier is chosen at routing on an estimate of the
	// prompt, which a playground request carries none of: re-run it with the
	// tokens the turn is booked on, as /v1/chat/completions does, so the row,
	// the org budget and the console all bill the request the same.
	result.Route.Reprice(inTok)
	cc := playgroundCacheCostWithTTL(result.Route, inTok, outTok, cacheRead, cacheCreation, resp.Usage.CacheCreation1hTokens())
	// Reasoning is a subset of output tokens; it is recorded for observability
	// only and never added on top of the output count.
	chatExtra := &playgroundUsageExtra{
		ReasoningTokens:       reasoningTokensOf(resp.Usage.CompletionTokensDetails),
		CacheCreation1hTokens: resp.Usage.CacheCreation1hTokens(),
		// What the engine's KV prefix cache wrote: recorded, never priced.
		EngineCacheCreatedTokens: resp.Usage.CreatedCacheTokens(),
		TokensEstimated:          estimated,
	}

	// Response-side guardrail check
	if h.guardrailSvc != nil && h.guardrailSvc.IsEnabled() {
		respText := ""
		if len(resp.Choices) > 0 {
			respText = domain.ContentText(resp.Choices[0].Message.Content)
		}

		if respText != "" {
			grCtx, grCancel := guardResponseCtx(c, h.guardrailSvc)
			defer grCancel()
			grResult, grErr := h.guardrailSvc.Check(grCtx, &guardrail.CheckRequest{
				Content:   respText,
				Direction: guardrail.DirectionResponse,
				Model:     req.Model,
				APIKeyID:  0,
				TeamID:    c.GetInt64("team_id"),
				OrgID:     orgID,
				Prompt:    guardLastUserText(req.Messages),
			})
			// refuse answers the console with a refusal, with the status and the
			// message the row then carries (see pgRefuse), and writes the turn:
			// the upstream tokens were already consumed, so it is recorded — and
			// booked on the request as a delivered answer is booked — before
			// returning, whoever gets to see the answer.
			refuseAnswer := func(status int, kind, message, rule string, truncated bool) {
				pgRefuse(c, status, message)
				publishPlaygroundUsage(c, result.Route, inTok, outTok, cc)
				go h.logUsage(c.GetHeader("X-Session-ID"), orgID, c.GetInt64("team_id"), middleware.UsageAttribution(c), openaiReq,
					inTok, outTok, cacheRead, cacheCreation, &cc, chatExtra,
					result.Route, pn, latencyMs, 0, result.FallbackCount, totalRetries,
					true, rule, truncated, "", pgRefusalOf(c), "")
				c.JSON(status, gin.H{"error": gin.H{"type": kind, "message": message}})
			}
			if grErr != nil {
				if h.guardrailSvc.IsFailOpen() {
					slog.Warn("playground: guardrail response check failed, fail-open", "error", grErr)
				} else {
					// Fail-closed: an answer that could not be verified is not
					// delivered — /v1/chat/completions refuses it the same way.
					slog.Error("playground: guardrail response check failed", "error", grErr)
					c.Set("guardrail_triggered", true)
					c.Set("guardrail_rule", "guardrail_unavailable")
					refuseAnswer(http.StatusServiceUnavailable, "guardrail_error", "guardrail service unavailable", "guardrail_unavailable", false)
					return
				}
			}
			// Partial coverage surfaced for usage/security observability.
			if grResult != nil && grResult.Truncated {
				c.Set("guardrail_truncated", true)
			}
			if grErr == nil && grResult != nil {
				if grResult.Blocked && (grResult.Action == "block" || grResult.Action == "review") {
					reason := "blocked by guardrail"
					if grResult.Reason != "" {
						reason = grResult.Reason
					}
					refuseAnswer(http.StatusBadRequest, "guardrail_blocked", reason, grResult.RuleName, grResult.Truncated)
					return
				}
				if grResult.Action == "mask" && grResult.MaskedContent != "" {
					c.Set("guardrail_triggered", true)
					c.Set("guardrail_rule", grResult.RuleName)
					resp.Choices[0].Message.Content = grResult.MaskedContent
				}
				if grResult.Action == "log" {
					c.Set("guardrail_triggered", true)
					c.Set("guardrail_rule", grResult.RuleName)
				}
			} else if grResult != nil && grResult.Action == "log" {
				c.Set("guardrail_triggered", true)
				c.Set("guardrail_rule", grResult.RuleName)
			}
		}
	}

	publishPlaygroundUsage(c, result.Route, inTok, outTok, cc)

	var respText string
	if len(resp.Choices) > 0 {
		respText = domain.ContentText(resp.Choices[0].Message.Content)
	}

	sessionID := c.GetHeader("X-Session-ID")
	teamID := c.GetInt64("team_id")
	grTriggered, grRule, grTruncated := guardrailContext(c)
	go h.logUsage(sessionID, orgID, teamID, middleware.UsageAttribution(c), openaiReq, inTok, outTok, cacheRead, cacheCreation, &cc, chatExtra,
		result.Route, pn, latencyMs, 0, result.FallbackCount, totalRetries, grTriggered, grRule, grTruncated, respText, nil, "")

	c.JSON(http.StatusOK, gin.H{
		"data": gin.H{
			"response": resp,
			"model":    result.Route.ProviderModel,
			"provider": pn,
			"tokens": gin.H{
				// What the row is booked on: the upstream's counts, or the estimate.
				"input": inTok, "output": outTok,
				// prompt-cache and reasoning counters the row is settled on (subsets of input / output)
				"cache_read_tokens": cacheRead, "cache_creation_tokens": cacheCreation,
				"reasoning_tokens": chatExtra.ReasoningTokens,
				// Same priced cost the usage row / org budget is settled on
				"cost": cc.Cost,
			},
			"latency_ms": latencyMs,
			"fallback":   playgroundFallback(result),
		},
	})
}

func (h *PlaygroundHandler) StreamChat(c *gin.Context) {
	req, ok := bindPlaygroundRequest(c)
	if !ok {
		return
	}

	orgID := c.GetInt64("org_id")
	routes, err := h.resolver.Resolve(c.Request.Context(), req.Model, orgID)
	if err != nil || len(routes) == 0 {
		slog.Error("playground: no route resolved for stream", "model", req.Model, "error", err)
		errorResp(c, http.StatusNotFound, ErrNoRouteForModel, fmt.Sprintf("no available route for model: %s", req.Model))
		return
	}

	c.Set("model", req.Model)
	c.Set("stream", true)

	routes = service.ExpandFallbackRoutes(c.Request.Context(), h.resolver, routes, orgID)
	config := service.ResolveFallbackConfig(routes)
	engine := h.newFallbackEngine(config)

	openaiReq := &domain.OpenAIRequest{
		Model:       req.Model,
		Messages:    req.Messages,
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stream:      true,
	}

	start := time.Now()
	c.Set(playgroundStartKey, start)
	var totalRetries int
	result := engine.ExecuteStream(c.Request.Context(), routes,
		func(ctx context.Context, route *router.RouteResult) (<-chan domain.SSEChunk, error) {
			reqCopy := *openaiReq
			reqCopy.Model = route.ProviderModel
			reqCopy.Stream = true
			if reqCopy.StreamOptions == nil {
				reqCopy.StreamOptions = &domain.StreamOptions{IncludeUsage: true}
			}
			pn := route.Provider.Name()
			if h.activeTracker != nil {
				h.activeTracker.Incr(ctx, pn)
			}
			retryCfg := route.RetryConfig
			if len(routes) > 1 {
				retryCfg.NumRetries = 0
			}
			var ch <-chan domain.SSEChunk
			rr := provider.WithRetry(ctx, retryCfg, h.budget, func(attemptCtx context.Context) error {
				attemptCtx = upstream.WithProviderName(attemptCtx, route.Provider.Name())
				attemptCtx = upstream.WithProviderModel(attemptCtx, route.ProviderModel)
				attemptCtx = upstream.WithProviderBaseURL(attemptCtx, route.ProviderRow.BaseURL)
				var callErr error
				ch, callErr = route.Provider.StreamChat(attemptCtx, &reqCopy, route.ProviderRow.APIKey)
				return callErr
			})
			totalRetries += rr.RetriesUsed
			if h.activeTracker != nil {
				h.activeTracker.Decr(ctx, pn)
			}
			if rr.Err != nil {
				return nil, rr.Err
			}
			return ch, nil
		},
	)

	if result.FinalError != nil {
		slog.Error("playground: stream request failed", "model", req.Model, "error", result.FinalError)
		/* 链路明细随错误透出：全坏链时前端诊断面板仍可呈现逐行尝试（谁失败/谁被跳过） */
		c.JSON(mapPlaygroundErrorStatus(result.FinalError), gin.H{"error": safeProviderError(result.FinalError), "fallback": playgroundFallback(result)})
		return
	}

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		slog.Error("playground: response writer does not support flushing")
		errorResp(c, http.StatusInternalServerError, ErrStreamingNotSupported, "streaming not supported")
		return
	}

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
	flusher.Flush()

	pn := result.Route.ProviderRow.Name
	c.Set("provider", pn)
	c.Set("input_price", result.Route.InputPrice)
	c.Set("output_price", result.Route.OutputPrice)
	if result.CancelStream != nil {
		defer result.CancelStream()
	}

	var inputTokens, outputTokens, cacheRead, cacheCreation, cacheCreation1h, reasoningTokens, engineCacheCreated int
	// The output estimate is taken once over everything tallied, never per
	// delta: on its own a short ASCII delta rounds down to zero tokens.
	var outputTally token.Tally
	var modelRespBuf strings.Builder
	var gotDone bool
	ctxDone := c.Request.Context().Done()

	// Usage frames are merged field-wise: a frame that reports only part of
	// the counts (e.g. a trailing completion-only frame) must not erase what an
	// earlier frame captured. Reasoning and tool arguments are output tokens
	// too — they feed the estimate used when the upstream reported no usage.
	var accUsage *domain.OpenAIChunkUsage
	consume := func(u *domain.OpenAIChunkUsage, delta domain.OpenAIChunkDelta) {
		if u != nil {
			accUsage = domain.MergeChunkUsage(accUsage, u)
			inputTokens = accUsage.PromptTokens
			outputTokens = accUsage.CompletionTokens
			cacheRead, cacheCreation = accUsage.CacheReadTokens(), accUsage.CacheCreationTokens
			cacheCreation1h = accUsage.CacheCreation1hTokens()
			engineCacheCreated = accUsage.CreatedCacheTokens()
			if accUsage.CompletionTokensDetails != nil {
				reasoningTokens = accUsage.CompletionTokensDetails.ReasoningTokens
			}
		}
		outputTally.Add(delta.Content)
		outputTally.Add(delta.ReasoningContent)
		outputTally.Add(delta.Refusal)
		modelRespBuf.WriteString(delta.Content)
		if delta.Refusal != "" {
			modelRespBuf.WriteString(delta.Refusal)
		}
		for _, tc := range delta.ToolCalls {
			outputTally.Add(tc.Function.Name)
			outputTally.Add(tc.Function.Arguments)
		}
	}
	// streamWrapper is the output guardrail's wrapper over the upstream's
	// stream, when the guardrail is on. It sees every frame, whatever it then
	// does with them; unreleasedOutput counts what it saw and the loop never
	// took.
	var streamWrapper *guardrail.StreamGuardrailWrapper
	var unreleasedOutput int
	// takeWrapperAccounting books what the wrapper saw and the loop never
	// took. Under strict inspection the wrapper holds every frame back until
	// one check at the end, and a stream that broke off first — the client
	// left, the upstream cut it — never gets there: the frames are dropped,
	// the usage frame among them (it is the upstream's last). The upstream
	// generated and billed that output all the same, and reported what it
	// could: both are on the wrapper, and the turn is booked on them — the
	// reported usage first, an estimate of everything the stream carried
	// otherwise. As the gateway's chat stream books it.
	takeWrapperAccounting := func() {
		if streamWrapper == nil {
			return
		}
		consume(streamWrapper.Usage(), domain.OpenAIChunkDelta{})
		unreleasedOutput = max(unreleasedOutput, streamWrapper.OutputEstimate())
	}
	// The clock of the time to first token starts with the first thing the model
	// wrote (the gateway's own rule for it), and is taken when the delta reaches
	// the gateway — before the client is written to, so a slow reader does not
	// lengthen it.
	noteFirstToken := func(chunk *domain.OpenAIChunk) {
		if len(chunk.Choices) > 0 && translator.StreamDeltaWrote(chunk.Choices[0].Delta) {
			notePlaygroundFirstToken(c)
		}
	}

	if h.guardrailSvc != nil && h.guardrailSvc.IsEnabled() {
		streamWrapper = guardrail.NewStreamGuardrailWrapper(result.StreamCh, h.guardrailSvc, req.Model, 0, c.GetInt64("team_id"), orgID, c.Request.Context())
		streamWrapper.SetTurnPrompt(guardLastUserText(req.Messages))
	guardLoop:
		for {
			select {
			case <-ctxDone:
				if pgStreamStoppedByOutputGate(c) {
					// The route's output gate stopped the stream where it was
					// written and cancelled the request (incremental mode).
					slog.Info("playground: stream stopped by the output guardrail", "model", req.Model)
				} else {
					slog.Info("playground: client disconnected during stream", "model", req.Model)
				}
				break guardLoop
			default:
			}
			sr := streamWrapper.Next(c.Request.Context())
			if sr.Done {
				break
			}
			if sr.Blocked != nil {
				c.Set("guardrail_triggered", true)
				c.Set("guardrail_rule", sr.Blocked.RuleName)
				if sr.Blocked.Action == "mask" && sr.Blocked.MaskedContent != "" {
					maskData, _ := json.Marshal(map[string]any{
						"type":    "guardrail_masked",
						"content": sr.Blocked.MaskedContent,
					})
					fmt.Fprintf(c.Writer, "data: %s\n\n", maskData)
					flusher.Flush()
					continue
				}
				reason := "blocked by guardrail"
				if sr.Blocked.Reason != "" {
					reason = sr.Blocked.Reason
				}
				errData, _ := json.Marshal(map[string]any{
					"error": map[string]string{"type": "guardrail_blocked", "message": reason},
				})
				fmt.Fprintf(c.Writer, "data: %s\n\n", errData)
				fmt.Fprintln(c.Writer, "data: [DONE]")
				fmt.Fprintln(c.Writer)
				flusher.Flush()
				// Upstream tokens were already consumed — record usage before returning.
				// The guardrail refuses the answer, not what it cost: its usage
				// frame may have been buffered with the content now discarded, and
				// what it never released still counts as generated.
				takeWrapperAccounting()
				// Fallback to estimation when no usage frame arrived, as at the
				// end of this handler: the output from everything the upstream
				// produced, released or not; the input from the request.
				outTok, estimated := outputTokens, false
				if outTok == 0 {
					outTok = max(outputTally.Estimate(), unreleasedOutput)
					estimated = true
				}
				if inputTokens == 0 && openaiReq.Messages != nil {
					inputTokens = service.EstimateChatInputTokens(openaiReq)
					estimated = true
				}
				result.Route.Reprice(inputTokens)
				cc := playgroundCacheCost(result.Route, inputTokens, outTok, cacheRead, cacheCreation)
				// Booked on the request as a delivered stream is (see the end of
				// this handler): the upstream generated and billed it all the same.
				publishPlaygroundUsage(c, result.Route, inputTokens, outTok, cc)
				// Refused: the row says how the stream ended (see pgRefusal).
				pgRefuseStream(c)
				_, _, grTrunc := guardrailContext(c)
				go h.logUsage(c.GetHeader("X-Session-ID"), orgID, c.GetInt64("team_id"), middleware.UsageAttribution(c), openaiReq, inputTokens, outTok, cacheRead, cacheCreation, &cc,
					&playgroundUsageExtra{ReasoningTokens: reasoningTokens, EngineCacheCreatedTokens: engineCacheCreated, TokensEstimated: estimated},
					result.Route, pn, time.Since(start).Milliseconds(), playgroundFirstTokenMs(c), result.FallbackCount, totalRetries,
					true, sr.Blocked.RuleName, grTrunc, modelRespBuf.String(), pgRefusalOf(c), "")
				return
			}
			chunk := sr.Chunk
			if chunk == nil || chunk.Done {
				if chunk != nil && chunk.Done {
					gotDone = true
				}
				continue
			}
			noteFirstToken(chunk.Chunk)
			data, err := json.Marshal(chunk.Chunk)
			if err != nil {
				slog.Warn("playground: marshal stream chunk failed", "error", err)
				continue
			}
			fmt.Fprintf(c.Writer, "data: %s\n\n", data)
			flusher.Flush()
			if chunk.Chunk.Usage != nil || len(chunk.Chunk.Choices) > 0 {
				var delta domain.OpenAIChunkDelta
				if len(chunk.Chunk.Choices) > 0 {
					delta = chunk.Chunk.Choices[0].Delta
				}
				consume(chunk.Chunk.Usage, delta)
			}
		}
	} else {
	plainLoop:
		for chunk := range result.StreamCh {
			select {
			case <-ctxDone:
				slog.Info("playground: client disconnected during stream", "model", req.Model)
				break plainLoop
			default:
			}
			if chunk.Done {
				gotDone = true
				break
			}
			if chunk.Chunk == nil {
				continue
			}
			noteFirstToken(chunk.Chunk)
			data, err := json.Marshal(chunk.Chunk)
			if err != nil {
				slog.Warn("playground: marshal stream chunk failed", "error", err)
				continue
			}
			fmt.Fprintf(c.Writer, "data: %s\n\n", data)
			flusher.Flush()
			if chunk.Chunk.Usage != nil || len(chunk.Chunk.Choices) > 0 {
				var delta domain.OpenAIChunkDelta
				if len(chunk.Chunk.Choices) > 0 {
					delta = chunk.Chunk.Choices[0].Delta
				}
				consume(chunk.Chunk.Usage, delta)
			}
		}
	}

	// A stream the route's output gate stopped (incremental mode) comes out of
	// the loop the way a client that left does: the gate failed a write and
	// cancelled the request. The console already has its refusal; the row says
	// the guardrail ended the stream (see pgRefusal), not that it broke off.
	takeWrapperAccounting()

	stoppedByGate := !gotDone && pgStreamStoppedByOutputGate(c)
	if stoppedByGate {
		pgRefuseStream(c)
	}

	// An upstream stream that ended without [DONE] is a truncation, not a
	// completion: name it (same marker the gateway's /v1/chat/completions
	// emits) instead of closing with a [DONE] that would precede the usage
	// event and be repeated after it. The single [DONE] is sent last.
	if !gotDone && !stoppedByGate {
		slog.Warn("playground: stream disconnected mid-stream", "model", req.Model)
		fmt.Fprintf(c.Writer, "data: %s\n\n", `{"error":{"type":"stream_interrupted","message":"upstream stream ended unexpectedly"}}`)
		flusher.Flush()
	}

	// How the stream ended, for the row — as the gateway's chat stream names it
	// (model.StreamEndOf): whole, cut by the upstream, or abandoned by the client.
	// A refusal noted above says the guardrail stopped it instead.
	pgStreamEnded(c, gotDone, !gotDone && !stoppedByGate && c.Request.Context().Err() != nil)

	// Fallback to estimation when the upstream's usage frame did not arrive —
	// it is its last message, so a stream that ends before it reported none.
	// As the gateway's stream does: the output from the text the upstream
	// produced, the input from the request. Either makes the row an estimate.
	estimated := false
	if outputTokens == 0 {
		outputTokens = max(outputTally.Estimate(), unreleasedOutput)
		estimated = true
	}
	if inputTokens == 0 && openaiReq.Messages != nil {
		inputTokens = service.EstimateChatInputTokens(openaiReq)
		estimated = true
	}
	latencyMs := time.Since(start).Milliseconds()
	firstTokenMs := playgroundFirstTokenMs(c)
	// A pricing rule's context tier is re-run with the tokens the upstream
	// reported (see Chat). Price before the usage event so the console shows
	// the same number the usage row / org budget is settled on (cache
	// discounts included).
	result.Route.Reprice(inputTokens)
	cc := playgroundCacheCostWithTTL(result.Route, inputTokens, outputTokens, cacheRead, cacheCreation, cacheCreation1h)
	publishPlaygroundUsage(c, result.Route, inputTokens, outputTokens, cc)

	// Send usage metadata before [DONE]
	usageData, _ := json.Marshal(map[string]any{
		"type": "usage",
		"data": map[string]any{
			"input":      inputTokens,
			"output":     outputTokens,
			"latency_ms": latencyMs,
			// The time to the model's first output, as the usage row records it;
			// null when nothing the model wrote arrived.
			"first_token_ms": nullableMs(firstTokenMs),
			"provider":       pn,
			"fallback":       playgroundFallback(result),
			// prompt-cache and reasoning counters the usage row is settled on (subsets of input / output)
			"cache_read_tokens":     cacheRead,
			"cache_creation_tokens": cacheCreation,
			"reasoning_tokens":      reasoningTokens,
			// Same priced cost the usage row / org budget is settled on
			"cost": cc.Cost,
		},
	})
	fmt.Fprintf(c.Writer, "data: %s\n\n", usageData)
	flusher.Flush()

	fmt.Fprintln(c.Writer, "data: [DONE]")
	fmt.Fprintln(c.Writer)
	flusher.Flush()

	sessionID := c.GetHeader("X-Session-ID")
	teamID := c.GetInt64("team_id")
	grTriggered, grRule, grTruncated := guardrailContext(c)
	// Read here, not in the goroutine: the request is left once this returns.
	refused, streamEnd := pgRefusalOf(c), pgStreamEndOf(c)
	go h.logUsage(sessionID, orgID, teamID, middleware.UsageAttribution(c), openaiReq, inputTokens, outputTokens, cacheRead, cacheCreation, &cc,
		&playgroundUsageExtra{ReasoningTokens: reasoningTokens, CacheCreation1hTokens: cacheCreation1h, EngineCacheCreatedTokens: engineCacheCreated, TokensEstimated: estimated},
		result.Route, pn, latencyMs, firstTokenMs, result.FallbackCount, totalRetries, grTriggered, grRule, grTruncated, modelRespBuf.String(), refused, streamEnd)
}

// reasoningTokensOf reads the reasoning subset of an upstream completion
// usage (0 when the upstream reports no detail).
func reasoningTokensOf(d *domain.CompletionTokensDetails) int {
	if d != nil {
		return d.ReasoningTokens
	}
	return 0
}

// promptCacheTokens pairs the two prompt-cache counters of an OpenAI-shaped usage
// block (response or stream chunk): the read side from prompt_tokens_details.cached_tokens
// or the DeepSeek dialect field, the write side from the internal-only
// cache_creation_tokens (set by the Anthropic adapter on the way back).
func promptCacheTokens(details *domain.PromptTokensDetails, dialectHit, creation int) (read, write int) {
	return domain.CacheReadTokensOf(details, dialectHit), creation
}

// playgroundListInputPrice is the mapping's input price before any pricing
// rule: where a rule priced the route, InputPrice is the rule's.
func playgroundListInputPrice(route *router.RouteResult) float64 {
	if route.Pricing != nil {
		return route.Pricing.ListIn
	}
	return route.InputPrice
}

// playgroundCacheCost prices one playground request under the mapping's prompt-cache
// pricing exactly like /v1/chat/completions: cache tokens at the input price by
// default, the mapping's cache_read_multiplier / cache_write_multiplier when set. A
// playground row and an API row for the same mapping therefore carry the same cost
// and the same cache discount.
func playgroundCacheCost(route *router.RouteResult, in, out, cacheRead, cacheCreation int) service.CacheCost {
	return playgroundCacheCostWithTTL(route, in, out, cacheRead, cacheCreation, 0)
}

func playgroundCacheCostWithTTL(route *router.RouteResult, in, out, cacheRead, cacheCreation, cacheWrite1h int) service.CacheCost {
	return playgroundChatCachePricing(route).
		CostWithTTL(in, out, cacheRead, cacheCreation, cacheWrite1h, route.InputPrice, route.OutputPrice)
}

func playgroundChatCachePricing(route *router.RouteResult) service.CachePricing {
	return service.CachePricingOf(service.DefaultCachePricing("openai"), route.ExtraConfig)
}

// publishPlaygroundUsage books on the request context what a playground chat
// request cost: the tokens, the route's prices and the priced cost — the
// numbers its usage row carries. The budget middleware that runs after the
// handler (middleware.AdminReportBudgetUsage) charges what the context says,
// so a request the handler does not book here is free to the org and team
// budgets however much its row says. Every chat path books the same way, a
// delivered answer and one the output guardrail refuses alike: the upstream
// generated and billed both, and the gateway's handlers book a refused answer
// the same way.
func publishPlaygroundUsage(c *gin.Context, route *router.RouteResult, inputTokens, outputTokens int, cost service.CacheCost) {
	c.Set("provider", route.ProviderRow.Name)
	c.Set("input_tokens", inputTokens)
	c.Set("output_tokens", outputTokens)
	c.Set("input_price", route.InputPrice)
	c.Set("output_price", route.OutputPrice)
	// The budget middleware charges this number, so the org budget and the
	// usage row agree (it would otherwise price the tokens at list).
	c.Set("cost", cost.Cost)
}

// playgroundPricingInputs is what the billing lines need to split a
// playground row's cost (service.BuildBillingLines). A chat row is priced as
// playgroundCacheCostWithTTL prices it, at no service tier; a Responses row
// under its tier and tool prices, which priceResponsesUsage leaves on extra.
// A playground row records no pricing record, so when a pricing rule priced
// the route the mapping's list prices are said here: its lines still name
// them, as an API row's lines read them off the row's own record.
func playgroundPricingInputs(route *router.RouteResult, extra *playgroundUsageExtra) *service.PricingInputs {
	inputs := service.TokenPricingInputs(playgroundChatCachePricing(route), 1)
	if extra != nil && extra.PricingInputs != nil {
		inputs = extra.PricingInputs
	}
	if route.Pricing != nil {
		inputs = inputs.WithListPrices(route.Pricing.ListIn, route.Pricing.ListOut)
	}
	return inputs
}

func (h *PlaygroundHandler) logUsage(
	sessionID string, orgID, teamID int64,
	// attr is read by the caller before detaching from the request; a
	// playground call carries the signed-in caller and no key.
	attr service.Attribution,
	req *domain.OpenAIRequest,
	inputTokens, outputTokens, cacheRead, cacheCreation int,
	// cost is the request's priced cost. nil = this path captured no upstream
	// usage: no cache fields, no precomputed cost and no recorded discount on
	// the row.
	cost *service.CacheCost,
	// extra is the Responses billing observability (tier, tools, reasoning);
	// nil for the chat paths.
	extra *playgroundUsageExtra,
	route *router.RouteResult, providerName string,
	// latencyMs is how long the whole request took; firstTokenMs the time until
	// the model's first output of a stream — 0 when there was none, which the
	// usage row carries as no first token (a non-stream request has none).
	latencyMs, firstTokenMs int64, fallbackCount, retryCount int,
	guardrailTriggered bool, guardrailRule string,
	guardrailTruncated bool,
	modelResponse string,
	// refused says the output guardrail refused the answer; nil for a
	// delivered one (see pgRefusal).
	refused *pgRefusal,
	// streamEnd is how a stream ended (model.StreamEndOf); "" for a non-stream
	// request. Read off the request before it is left (pgStreamEndOf).
	streamEnd string,
) {
	defer func() { recover() }()

	entry := attr.ApplyTo(&service.UsageEntry{
		RouteType:      "playground",
		ModelRequested: req.Model,
		ModelUsed:      route.ProviderModel,
		ProviderID:     route.ProviderRow.ID,
		TeamID:         teamID,
		OrgID:          orgID,
		InputTokens:    inputTokens,
		OutputTokens:   outputTokens,
		InputPrice:     route.InputPrice,
		OutputPrice:    route.OutputPrice,
		StatusCode:     http.StatusOK,
		LatencyMs:      latencyMs,
		FirstTokenMs:   firstTokenMs,
		FallbackCount:  fallbackCount,
		RetryCount:     retryCount,
	})
	// What the billing lines need, whichever way the row is priced: from the
	// captured cost, or — none was captured — from the token counts and the
	// route's prices (service.UsageEntry.cost).
	entry.PricingInputs = playgroundPricingInputs(route, extra)
	if cost != nil {
		entry.CacheReadTokens = cacheRead
		entry.CacheCreationTokens = cacheCreation
		entry.PrecomputedCost = cost.Cost
		entry.CacheDiscount = &cost.Discount
	}
	if extra != nil {
		entry.ReasoningTokens = extra.ReasoningTokens
		entry.CacheCreation1hTokens = extra.CacheCreation1hTokens
		entry.EngineCacheCreatedTokens = extra.EngineCacheCreatedTokens
		entry.TokensEstimated = extra.TokensEstimated
		entry.ServiceTier = extra.ServiceTier
		entry.ToolsUsed = extra.ToolsUsed
	}
	if guardrailTriggered {
		entry.GuardrailTriggered = true
		entry.GuardrailRule = guardrailRule
	}
	if guardrailTruncated {
		entry.GuardrailTruncated = true
	}
	if refused != nil {
		// Refused, not delivered: the row says so the way a gateway's does.
		refused.applyTo(entry)
	} else if streamEnd != "" {
		entry.StreamEnd = streamEnd
	}
	if h.usageSvc.IsContentLogEnabled() {
		entry.UserMessage = truncateMessages(req.Messages)
		entry.ModelResponse = truncateContent(modelResponse)
	}
	logCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h.usageSvc.Log(logCtx, entry)

	if h.latencySvc != nil {
		h.latencySvc.RecordLatency(logCtx, providerName, latencyMs)
	}
}

func truncateMessages(msgs []domain.OpenAIMessage) string {
	var b strings.Builder
	for _, m := range msgs {
		if m.Role == "user" {
			if s, ok := m.Content.(string); ok {
				b.WriteString(s)
				b.WriteByte('\n')
			}
		}
	}
	if b.Len() > 1000 {
		s := b.String()
		for len(s) > 1000 {
			_, size := utf8.DecodeLastRuneInString(s)
			s = s[:len(s)-size]
		}
		return s
	}
	return b.String()
}

const maxContentLen = 65536

func truncateContent(s string) string {
	if utf8.RuneCountInString(s) <= maxContentLen {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxContentLen])
}

func guardrailContext(c *gin.Context) (triggered bool, rule string, truncated bool) {
	if v, ok := c.Get("guardrail_triggered"); ok {
		if b, _ := v.(bool); b {
			triggered = true
		}
	}
	if v, ok := c.Get("guardrail_rule"); ok {
		if s, _ := v.(string); s != "" {
			rule = s
		}
	}
	if v, ok := c.Get("guardrail_truncated"); ok {
		if b, _ := v.(bool); b {
			truncated = true
		}
	}
	return
}

// --- time to first token ---
//
// A playground stream records the time until the model's first output reached
// the gateway — the usage row's first_token_ms, as the gateway's streams record
// theirs. It used to record none: the playground's handlers are a mirror of the
// gateway's, and were left behind when /v1/responses got its own.

// playgroundStartKey holds when the request began; a stream's time to first
// token is measured from it, as its latency is.
const playgroundStartKey = "playground_start"

// playgroundFirstTokenKey holds the moment the model's first output of a
// stream reached the gateway.
const playgroundFirstTokenKey = "playground_first_token_at"

// playgroundFirstTokenMsKey holds that moment as a count of milliseconds,
// from the first time a request that has one asks for it (see
// playgroundFirstTokenMs).
const playgroundFirstTokenMsKey = "playground_first_token_ms"

// notePlaygroundFirstToken records, once, that the model's first output of a
// stream has arrived. The time is taken when the output reaches the gateway,
// not the client: a client that reads slowly, or a strict guardrail that holds
// the whole stream back until its end, must not lengthen it.
func notePlaygroundFirstToken(c *gin.Context) {
	if _, ok := c.Get(playgroundFirstTokenKey); !ok {
		c.Set(playgroundFirstTokenKey, time.Now())
	}
}

// playgroundFirstTokenMs is the time from the request's start to the model's
// first output of a stream; 0 when none arrived, which the usage row carries as
// no first token. A stream's console event and its usage row are written
// moments apart, and two readings could fall on either side of a millisecond
// and disagree by one — so the count is fixed the first time it is read once
// the first output has arrived (the moment itself never moves after that).
func playgroundFirstTokenMs(c *gin.Context) int64 {
	if v, ok := c.Get(playgroundFirstTokenMsKey); ok {
		return v.(int64)
	}
	v, ok := c.Get(playgroundFirstTokenKey)
	if !ok {
		return 0
	}
	s, ok := c.Get(playgroundStartKey)
	if !ok {
		return 0
	}
	at, _ := v.(time.Time)
	start, _ := s.(time.Time)
	ms := at.Sub(start).Milliseconds()
	c.Set(playgroundFirstTokenMsKey, ms)
	return ms
}

// nullableMs is a millisecond count as the console's usage event carries it:
// the number, or null when there is none — the row's NULL for the same value.
func nullableMs(ms int64) any {
	if ms > 0 {
		return ms
	}
	return nil
}

// --- Multimodal handlers ---

type PlaygroundImageRequest struct {
	Model   string `json:"model" binding:"required"`
	Prompt  string `json:"prompt" binding:"required"`
	N       int    `json:"n,omitempty"`
	Size    string `json:"size,omitempty"`
	Quality string `json:"quality,omitempty"`
}

type PlaygroundTTSRequest struct {
	Model          string  `json:"model" binding:"required"`
	Input          string  `json:"input" binding:"required"`
	Voice          string  `json:"voice" binding:"required"`
	ResponseFormat string  `json:"response_format,omitempty"`
	Speed          float64 `json:"speed,omitempty"`
}

type PlaygroundVideoRequest struct {
	Model          string `json:"model" binding:"required"`
	Prompt         string `json:"prompt" binding:"required"`
	AspectRatio    string `json:"aspect_ratio,omitempty"`
	Duration       int    `json:"duration,omitempty"`
	ReferenceImage string `json:"reference_image,omitempty"`
}

func (h *PlaygroundHandler) ImageGenerate(c *gin.Context) {
	var req PlaygroundImageRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		errorResp(c, http.StatusBadRequest, ErrModelRequired, "model and prompt are required")
		return
	}
	if req.N <= 0 {
		req.N = 1
	} else if req.N > 4 {
		req.N = 4
	}

	start := time.Now()
	c.Set("model", req.Model)

	orgID := c.GetInt64("org_id")
	routes, err := h.resolver.Resolve(c.Request.Context(), req.Model, orgID)
	if err != nil || len(routes) == 0 {
		errorResp(c, http.StatusNotFound, ErrNoRouteForModel, fmt.Sprintf("no available route for model: %s", req.Model))
		return
	}

	// Session affinity intentionally skipped for playground — interactive testing does not need sticky sessions
	routes = service.ExpandFallbackRoutes(c.Request.Context(), h.resolver, routes, orgID)
	var imageRoutes []*router.RouteResult
	for _, r := range routes {
		if _, ok := r.Provider.(provider.ImageProvider); ok {
			imageRoutes = append(imageRoutes, r)
		}
	}
	if len(imageRoutes) == 0 {
		errorResp(c, http.StatusNotFound, ErrNoImageProvider, "no image provider available")
		return
	}

	config := service.ResolveFallbackConfig(imageRoutes)
	engine := h.newFallbackEngine(config)

	var totalRetries int
	result := engine.ExecuteNonStream(c.Request.Context(), imageRoutes,
		func(ctx context.Context, route *router.RouteResult) (any, error) {
			ip := route.Provider.(provider.ImageProvider)
			imgReq := domain.ImageRequest{
				Model:   route.ProviderModel,
				Prompt:  req.Prompt,
				N:       req.N,
				Size:    req.Size,
				Quality: req.Quality,
			}
			pn := route.Provider.Name()
			if h.activeTracker != nil {
				h.activeTracker.Incr(ctx, pn)
			}
			retryCfg := route.RetryConfig
			if len(imageRoutes) > 1 {
				retryCfg.NumRetries = 0
			}
			var resp *domain.ImageResponse
			rr := provider.WithRetry(ctx, retryCfg, h.budget, func(attemptCtx context.Context) error {
				attemptCtx = upstream.WithProviderName(attemptCtx, route.Provider.Name())
				attemptCtx = upstream.WithProviderModel(attemptCtx, route.ProviderModel)
				attemptCtx = upstream.WithProviderBaseURL(attemptCtx, route.ProviderRow.BaseURL)
				var callErr error
				resp, callErr = ip.GenerateImage(attemptCtx, &imgReq, route.ProviderRow.APIKey)
				return callErr
			})
			totalRetries += rr.RetriesUsed
			if h.activeTracker != nil {
				h.activeTracker.Decr(ctx, pn)
			}
			if rr.Err != nil {
				return nil, rr.Err
			}
			return resp, nil
		},
	)

	if result.FinalError != nil {
		slog.Error("playground: image generation failed", "model", req.Model, "error", result.FinalError)
		c.JSON(mapPlaygroundErrorStatus(result.FinalError), gin.H{"error": safeProviderError(result.FinalError)})
		return
	}

	resp, ok := result.Response.(*domain.ImageResponse)
	if !ok || resp == nil {
		slog.Error("playground: unexpected image response type", "model", req.Model)
		errorResp(c, http.StatusBadGateway, ErrUnexpectedResponse, "unexpected response")
		return
	}
	route := result.Route
	pn := route.ProviderRow.Name

	// Fill-in: some providers silently ignore the n parameter and return
	// fewer images than requested. Generate the deficit in parallel.
	if req.N > 1 && len(resp.Data) < req.N {
		remaining := req.N - len(resp.Data)
		slog.Info("playground: filling image deficit",
			"model", req.Model, "requested", req.N, "received", len(resp.Data), "filling", remaining)

		ip := route.Provider.(provider.ImageProvider)
		apiKey := route.ProviderRow.APIKey

		fills := make([][]domain.ImageData, remaining)
		var wg sync.WaitGroup
		for i := 0; i < remaining; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				fillReq := &domain.ImageRequest{
					Model:   route.ProviderModel,
					Prompt:  req.Prompt,
					N:       1,
					Size:    req.Size,
					Quality: req.Quality,
				}
				fillResp, err := ip.GenerateImage(c.Request.Context(), fillReq, apiKey)
				if err != nil {
					slog.Warn("playground: fill-in image request failed", "error", err)
					return
				}
				fills[idx] = fillResp.Data
			}(i)
		}
		wg.Wait()

		for _, f := range fills {
			resp.Data = append(resp.Data, f...)
		}
	}

	latencyMs := time.Since(start).Milliseconds()

	pricing := service.ResolvePricing(route.ExtraConfig)
	// Same size/quality tier pricing as the commercial /v1/images route.
	unitPrice := service.ResolveImagePrice(&pricing, req.Size, req.Quality)
	if unitPrice <= 0 {
		slog.Warn("playground: image model has no pricing configured (extra_config.pricing) — recorded as free", "model", req.Model)
	}
	// Bill what was actually delivered (post fill-in), not what was asked:
	// providers may return fewer images than requested and fill-in may add extras.
	imageCount := len(resp.Data)
	var cost float64
	if unitPrice > 0 {
		cost = unitPrice * float64(imageCount)
	}

	c.Set("provider", pn)
	c.Set("input_tokens", 0)
	c.Set("output_tokens", 0)
	c.Set("input_price", unitPrice)
	c.Set("output_price", 0)
	c.Set("cost", cost)

	teamID := c.GetInt64("team_id")
	grTriggered, grRule, grTruncated := guardrailContext(c)
	attr := middleware.UsageAttribution(c)
	go func() {
		defer func() { recover() }()
		bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		entry := attr.ApplyTo(&service.UsageEntry{
			RouteType:       "playground_image",
			ModelRequested:  req.Model,
			ModelUsed:       route.ProviderModel,
			ProviderID:      route.ProviderRow.ID,
			TeamID:          teamID,
			OrgID:           orgID,
			StatusCode:      http.StatusOK,
			LatencyMs:       latencyMs,
			FallbackCount:   result.FallbackCount,
			RetryCount:      totalRetries,
			PrecomputedCost: cost,
			ImageCount:      imageCount,
			ImageSize:       req.Size,
			ImageQuality:    req.Quality,
			Meters:          []service.Meter{service.ImageMeter(imageCount, unitPrice, req.Size, req.Quality)},
		})
		if grTriggered {
			entry.GuardrailTriggered = true
			entry.GuardrailRule = grRule
		}
		if grTruncated {
			entry.GuardrailTruncated = true
		}
		h.usageSvc.Log(bgCtx, entry)
		if h.latencySvc != nil {
			h.latencySvc.RecordLatency(bgCtx, pn, latencyMs)
		}
	}()

	c.JSON(http.StatusOK, gin.H{
		"data": gin.H{
			"images":   resp.Data,
			"model":    route.ProviderModel,
			"provider": pn,
			"cost":     cost,
		},
	})
}

func (h *PlaygroundHandler) TextToSpeech(c *gin.Context) {
	var req PlaygroundTTSRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		errorResp(c, http.StatusBadRequest, ErrModelRequired, "model, input, and voice are required")
		return
	}

	start := time.Now()
	c.Set("model", req.Model)

	orgID := c.GetInt64("org_id")
	routes, err := h.resolver.Resolve(c.Request.Context(), req.Model, orgID)
	if err != nil || len(routes) == 0 {
		errorResp(c, http.StatusNotFound, ErrNoRouteForModel, fmt.Sprintf("no available route for model: %s", req.Model))
		return
	}

	routes = service.ExpandFallbackRoutes(c.Request.Context(), h.resolver, routes, orgID)
	var capable []*router.RouteResult
	for _, r := range routes {
		if _, ok := r.Provider.(provider.AudioProvider); ok {
			capable = append(capable, r)
		}
	}
	if len(capable) == 0 {
		errorResp(c, http.StatusNotFound, ErrNoAudioProvider, "no audio provider available")
		return
	}

	var audioStream io.ReadCloser
	var contentType string
	var successRoute *router.RouteResult
	var lastErr error

	for _, route := range capable {
		if h.health != nil && !h.health.IsHealthy(route.Provider.Name()) {
			continue
		}
		ap, _ := route.Provider.(provider.AudioProvider)
		pn := route.Provider.Name()
		if h.activeTracker != nil {
			h.activeTracker.Incr(c.Request.Context(), pn)
		}
		speechReq := domain.SpeechRequest{
			Model:          route.ProviderModel,
			Input:          req.Input,
			Voice:          req.Voice,
			ResponseFormat: req.ResponseFormat,
			Speed:          req.Speed,
		}
		stream, ct, err := ap.CreateSpeech(c.Request.Context(), &speechReq, route.ProviderRow.APIKey)
		if err != nil {
			if h.activeTracker != nil {
				h.activeTracker.Decr(c.Request.Context(), pn)
			}
			lastErr = err
			if h.health != nil {
				h.health.RecordFailure(route.Provider.Name())
			}
			if !provider.IsRetryableError(err) {
				break
			}
			continue
		}
		audioStream = stream
		contentType = ct
		successRoute = route
		break
	}

	if audioStream == nil {
		status := http.StatusBadGateway
		if lastErr != nil {
			status = mapPlaygroundErrorStatus(lastErr)
		}
		errorResp(c, status, ErrTTSFailed, "TTS failed")
		return
	}
	defer audioStream.Close()

	audioBuf := new(bytes.Buffer)
	n, err := io.Copy(audioBuf, io.LimitReader(audioStream, maxTTSAudioSize+1))
	if err != nil {
		slog.Error("playground: failed to buffer TTS audio", "error", err)
		errorResp(c, http.StatusBadGateway, ErrFailedProcessAudio, "failed to process audio")
		return
	}
	if n > maxTTSAudioSize {
		slog.Error("playground: TTS audio exceeds size limit", "bytes", n)
		errorResp(c, http.StatusBadGateway, ErrAudioTooLarge, "audio too large for playground (max 25 MB)")
		return
	}

	if h.activeTracker != nil {
		h.activeTracker.Decr(context.Background(), successRoute.Provider.Name())
	}
	if h.health != nil {
		h.health.RecordSuccess(successRoute.Provider.Name())
	}

	latencyMs := time.Since(start).Milliseconds()
	pn := successRoute.ProviderRow.Name

	pricing := service.ResolvePricing(successRoute.ExtraConfig)
	if pricing.Price <= 0 {
		slog.Warn("playground: TTS model has no pricing configured (extra_config.pricing) — recorded as free", "model", req.Model)
	}
	chars := utf8.RuneCountInString(req.Input)
	var cost float64
	if pricing.Price > 0 {
		cost = pricing.Price * float64(chars)
	}

	c.Set("provider", pn)
	c.Set("input_tokens", 0)
	c.Set("output_tokens", 0)
	c.Set("input_price", pricing.Price)
	c.Set("output_price", 0)
	c.Set("cost", cost)

	audioBase64 := "data:" + contentType + ";base64," + base64.StdEncoding.EncodeToString(audioBuf.Bytes())

	teamID := c.GetInt64("team_id")
	grTriggered, grRule, grTruncated := guardrailContext(c)
	attr := middleware.UsageAttribution(c)
	go func() {
		defer func() { recover() }()
		bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		entry := attr.ApplyTo(&service.UsageEntry{
			RouteType:       "playground_audio",
			ModelRequested:  req.Model,
			ModelUsed:       successRoute.ProviderModel,
			ProviderID:      successRoute.ProviderRow.ID,
			TeamID:          teamID,
			OrgID:           orgID,
			StatusCode:      http.StatusOK,
			LatencyMs:       latencyMs,
			PrecomputedCost: cost,
			Meters:          []service.Meter{service.SpeechCharMeter(chars, pricing.Price)},
		})
		if grTriggered {
			entry.GuardrailTriggered = true
			entry.GuardrailRule = grRule
		}
		if grTruncated {
			entry.GuardrailTruncated = true
		}
		h.usageSvc.Log(bgCtx, entry)
		if h.latencySvc != nil {
			h.latencySvc.RecordLatency(bgCtx, pn, latencyMs)
		}
	}()

	c.JSON(http.StatusOK, gin.H{
		"data": gin.H{
			"audio":        audioBase64,
			"content_type": contentType,
			"model":        successRoute.ProviderModel,
			"provider":     pn,
			"cost":         cost,
		},
	})
}

func (h *PlaygroundHandler) VideoGenerate(c *gin.Context) {
	var req PlaygroundVideoRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		errorResp(c, http.StatusBadRequest, ErrModelRequired, "model and prompt are required")
		return
	}

	// Validate reference image size: base64 encoded 10MB ≈ 13.3M characters
	if len(req.ReferenceImage) > 13_300_000 {
		errorResp(c, http.StatusBadRequest, ErrVideoTooLarge, "reference image exceeds size limit (max 10 MB)")
		return
	}

	if h.taskSvc != nil {
		if err := h.taskSvc.CheckStorageReady(); err != nil {
			errorResp(c, http.StatusServiceUnavailable, ErrEncryptionNotConfigured, err.Error())
			return
		}
	}

	c.Set("model", req.Model)

	orgID := c.GetInt64("org_id")
	routes, err := h.resolver.Resolve(c.Request.Context(), req.Model, orgID)
	if err != nil || len(routes) == 0 {
		errorResp(c, http.StatusNotFound, ErrNoRouteForModel, fmt.Sprintf("no available route for model: %s", req.Model))
		return
	}

	routes = service.ExpandFallbackRoutes(c.Request.Context(), h.resolver, routes, orgID)
	var videoRoutes []*router.RouteResult
	for _, r := range routes {
		if _, ok := r.Provider.(provider.VideoProvider); ok {
			videoRoutes = append(videoRoutes, r)
		}
	}
	if len(videoRoutes) == 0 {
		errorResp(c, http.StatusServiceUnavailable, ErrNoVideoProvider, "no video provider available")
		return
	}

	config := service.ResolveFallbackConfig(videoRoutes)
	engine := h.newFallbackEngine(config)

	var totalRetries int
	result := engine.ExecuteNonStream(c.Request.Context(), videoRoutes,
		func(ctx context.Context, route *router.RouteResult) (any, error) {
			vp := route.Provider.(provider.VideoProvider)
			videoReq := domain.VideoRequest{
				Model:          route.ProviderModel,
				Prompt:         req.Prompt,
				AspectRatio:    req.AspectRatio,
				Duration:       req.Duration,
				ReferenceImage: req.ReferenceImage,
			}
			pn := route.Provider.Name()
			if h.activeTracker != nil {
				h.activeTracker.Incr(ctx, pn)
			}
			retryCfg := route.RetryConfig
			if len(videoRoutes) > 1 {
				retryCfg.NumRetries = 0
			}
			var task *domain.VideoTask
			rr := provider.WithRetry(ctx, retryCfg, h.budget, func(attemptCtx context.Context) error {
				attemptCtx = upstream.WithProviderName(attemptCtx, route.Provider.Name())
				attemptCtx = upstream.WithProviderModel(attemptCtx, route.ProviderModel)
				attemptCtx = upstream.WithProviderBaseURL(attemptCtx, route.ProviderRow.BaseURL)
				var callErr error
				task, callErr = vp.SubmitVideoTask(attemptCtx, &videoReq, route.ProviderRow.APIKey)
				return callErr
			})
			totalRetries += rr.RetriesUsed
			if h.activeTracker != nil {
				h.activeTracker.Decr(ctx, pn)
			}
			if rr.Err != nil {
				return nil, rr.Err
			}
			return task, nil
		},
	)

	if result.FinalError != nil {
		slog.Error("playground: video task submission failed", "model", req.Model, "error", result.FinalError)
		c.JSON(mapPlaygroundErrorStatus(result.FinalError), gin.H{"error": safeProviderError(result.FinalError)})
		return
	}

	task, ok := result.Response.(*domain.VideoTask)
	if !ok || task == nil {
		slog.Error("playground: unexpected video task response type", "model", req.Model)
		errorResp(c, http.StatusBadGateway, ErrUnexpectedResponse, "unexpected response")
		return
	}

	route := result.Route
	pn := route.ProviderRow.Name

	// Store task mapping via shared VideoTaskService. The task carries the
	// caller's team and the budget scopes AdminBudgetCheck published, exactly
	// like the public /v1/videos handler: without them the completion cost
	// was logged under team 0 and reported to no budget, so Playground video
	// spend sat outside every team budget (audit #13).
	var budgetScopes []service.BudgetScope
	if v, ok := c.Get("budget_scopes"); ok {
		if scopes, ok := v.([]service.BudgetScope); ok {
			budgetScopes = scopes
		}
	}
	gwTaskID, err := h.taskSvc.SubmitTask(c.Request.Context(), service.VideoSubmitParams{
		UpstreamTaskID: task.TaskID,
		ProviderName:   pn,
		APIKey:         route.ProviderRow.APIKey,
		Model:          task.Model,
		OrgID:          orgID,
		APIKeyID:       0, // Playground: no API key
		TeamID:         c.GetInt64("team_id"),
		InputPrice:     route.InputPrice,
		// The mapping's price before any pricing rule, for the task's billing line.
		ListInputPrice: playgroundListInputPrice(route),
		Prompt:         truncateStr(req.Prompt, 200),
		BudgetScopes:   budgetScopes,
		Attribution:    middleware.UsageAttribution(c),
	})
	if err != nil {
		if errors.Is(err, service.ErrEncryptionNotConfigured) {
			errorResp(c, http.StatusServiceUnavailable, ErrEncryptionNotConfigured, err.Error())
			return
		}
		slog.Error("playground: failed to store video task", "error", err)
		errorResp(c, http.StatusInternalServerError, ErrUnexpectedResponse, "failed to store task")
		return
	}

	// Replace upstream task ID with gateway task ID for polling
	task.TaskID = gwTaskID

	c.Set("provider", pn)
	c.Set("input_tokens", 0)
	c.Set("output_tokens", 0)

	c.JSON(http.StatusOK, gin.H{
		"data": task,
	})
}

func (h *PlaygroundHandler) GetVideoStatus(c *gin.Context) {
	taskID := c.Param("taskId")
	if taskID == "" {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "taskId is required")
		return
	}

	orgID := c.GetInt64("org_id")

	// Delegate to shared VideoTaskService (handles provider lookup, billing dedup, tenant isolation)
	task, _, err := h.taskSvc.GetTask(c.Request.Context(), taskID, orgID)
	if err != nil {
		if errors.Is(err, service.ErrTaskNotFound) {
			errorResp(c, http.StatusNotFound, ErrVideoTaskNotFound, "video task not found or expired")
			return
		}
		if errors.Is(err, service.ErrEncryptionNotConfigured) {
			errorResp(c, http.StatusServiceUnavailable, ErrEncryptionNotConfigured, err.Error())
			return
		}
		slog.Error("playground: video status check failed", "taskId", taskID, "error", err)
		c.JSON(mapPlaygroundErrorStatus(err), gin.H{"error": safeProviderError(err)})
		return
	}

	// Set provider context for usage middleware (Playground already uses VideoTaskService billing)
	if task.ProviderName != "" {
		c.Set("provider", task.ProviderName)
	}
	c.Set("input_tokens", 0)
	c.Set("output_tokens", 0)

	c.JSON(http.StatusOK, gin.H{
		"data": task,
	})
}

func (h *PlaygroundHandler) Transcribe(c *gin.Context) {
	h.handleTranscribeOrTranslate(c, false)
}

func (h *PlaygroundHandler) Translate(c *gin.Context) {
	h.handleTranscribeOrTranslate(c, true)
}

func (h *PlaygroundHandler) handleTranscribeOrTranslate(c *gin.Context, isTranslate bool) {
	file, header, err := c.Request.FormFile("file")
	if err != nil {
		errorResp(c, http.StatusBadRequest, ErrFileRequired, "file field required")
		return
	}
	defer file.Close()

	fileData, err := io.ReadAll(io.LimitReader(file, maxRequestBody))
	if err != nil {
		errorResp(c, http.StatusBadRequest, ErrFailedReadFile, "failed to read file")
		return
	}

	req := domain.TranscriptionRequest{
		FileData:       fileData,
		FileName:       header.Filename,
		Model:          c.PostForm("model"),
		Language:       c.PostForm("language"),
		Prompt:         c.PostForm("prompt"),
		ResponseFormat: c.PostForm("response_format"),
	}
	if tempStr := c.PostForm("temperature"); tempStr != "" {
		if temp, err := strconv.ParseFloat(tempStr, 64); err == nil {
			req.Temperature = temp
		}
	}
	if req.Model == "" {
		errorResp(c, http.StatusBadRequest, ErrModelRequired, "model field required")
		return
	}

	start := time.Now()
	c.Set("model", req.Model)

	orgID := c.GetInt64("org_id")
	routes, err := h.resolver.Resolve(c.Request.Context(), req.Model, orgID)
	if err != nil || len(routes) == 0 {
		errorResp(c, http.StatusNotFound, ErrNoRouteForModel, fmt.Sprintf("no available route for model: %s", req.Model))
		return
	}

	routes = service.ExpandFallbackRoutes(c.Request.Context(), h.resolver, routes, orgID)
	var capable []*router.RouteResult
	for _, r := range routes {
		if _, ok := r.Provider.(provider.AudioProvider); ok {
			capable = append(capable, r)
		}
	}
	if len(capable) == 0 {
		errorResp(c, http.StatusNotFound, ErrNoAudioProvider, "no audio provider available")
		return
	}

	config := service.ResolveFallbackConfig(capable)
	engine := h.newFallbackEngine(config)

	var totalRetries int
	result := engine.ExecuteNonStream(c.Request.Context(), capable,
		func(ctx context.Context, route *router.RouteResult) (any, error) {
			ap := route.Provider.(provider.AudioProvider)
			reqCopy := req
			reqCopy.Model = route.ProviderModel
			// Billing needs the audio duration, which providers only return in
			// verbose_json. The playground builds its own response envelope, so
			// switching the internal format is invisible to the client.
			if reqCopy.ResponseFormat == "" || reqCopy.ResponseFormat == "json" {
				reqCopy.ResponseFormat = "verbose_json"
			}
			pn := route.Provider.Name()
			if h.activeTracker != nil {
				h.activeTracker.Incr(ctx, pn)
			}
			retryCfg := route.RetryConfig
			if len(capable) > 1 {
				retryCfg.NumRetries = 0
			}
			var resp *domain.TranscriptionResponse
			rr := provider.WithRetry(ctx, retryCfg, h.budget, func(attemptCtx context.Context) error {
				attemptCtx = upstream.WithProviderName(attemptCtx, route.Provider.Name())
				attemptCtx = upstream.WithProviderModel(attemptCtx, route.ProviderModel)
				attemptCtx = upstream.WithProviderBaseURL(attemptCtx, route.ProviderRow.BaseURL)
				var callErr error
				if isTranslate {
					resp, callErr = ap.Translate(attemptCtx, &reqCopy, route.ProviderRow.APIKey)
				} else {
					resp, callErr = ap.Transcribe(attemptCtx, &reqCopy, route.ProviderRow.APIKey)
				}
				return callErr
			})
			totalRetries += rr.RetriesUsed
			if h.activeTracker != nil {
				h.activeTracker.Decr(ctx, pn)
			}
			if rr.Err != nil {
				return nil, rr.Err
			}
			return resp, nil
		},
	)

	if result.FinalError != nil {
		action := "transcription"
		if isTranslate {
			action = "translation"
		}
		slog.Error("playground: audio "+action+" failed", "model", req.Model, "error", result.FinalError)
		c.JSON(mapPlaygroundErrorStatus(result.FinalError), gin.H{"error": safeProviderError(result.FinalError)})
		return
	}

	resp, ok := result.Response.(*domain.TranscriptionResponse)
	if !ok || resp == nil {
		slog.Error("playground: unexpected transcription response type", "model", req.Model)
		errorResp(c, http.StatusBadGateway, ErrUnexpectedResponse, "unexpected response")
		return
	}
	route := result.Route
	latencyMs := time.Since(start).Milliseconds()
	pn := route.ProviderRow.Name

	pricing := service.ResolvePricing(route.ExtraConfig)
	if pricing.Price <= 0 {
		slog.Warn("playground: transcription model has no pricing configured (extra_config.pricing) — recorded as free", "model", req.Model)
	}
	var cost float64
	if pricing.Price > 0 {
		if resp.Duration > 0 {
			cost = pricing.Price * resp.Duration
		} else {
			slog.Warn("playground: transcription returned no duration — cost recorded as 0 (pricing is per second)", "model", req.Model)
		}
	}

	c.Set("provider", pn)
	c.Set("input_price", pricing.Price)
	c.Set("input_tokens", 0)
	c.Set("output_tokens", 0)
	c.Set("output_price", 0)
	c.Set("cost", cost)

	// Response-side guardrail for transcribed text
	if h.guardrailSvc != nil && h.guardrailSvc.IsEnabled() && resp.Text != "" {
		grCtx, grCancel := guardResponseCtx(c, h.guardrailSvc)
		defer grCancel()
		grResult, grErr := h.guardrailSvc.Check(grCtx, &guardrail.CheckRequest{
			Content:   resp.Text,
			Direction: guardrail.DirectionResponse,
			Model:     req.Model,
			APIKeyID:  0,
			TeamID:    c.GetInt64("team_id"),
			OrgID:     orgID,
		})
		if grErr != nil {
			slog.Warn("playground: guardrail STT response check failed", "error", grErr)
		}
		// Partial coverage surfaced for usage/security observability.
		if grResult != nil && grResult.Truncated {
			c.Set("guardrail_truncated", true)
		}
		if grErr == nil && grResult != nil && grResult.Blocked {
			if grResult.Action == "block" {
				reason := "blocked by guardrail"
				if grResult.Reason != "" {
					reason = grResult.Reason
				}
				c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"type": "guardrail_blocked", "message": reason}})
				return
			}
			if grResult.Action == "mask" && grResult.MaskedContent != "" {
				c.Set("guardrail_triggered", true)
				c.Set("guardrail_rule", grResult.RuleName)
				resp.Text = grResult.MaskedContent
			}
			if grResult.Action == "log" {
				c.Set("guardrail_triggered", true)
				c.Set("guardrail_rule", grResult.RuleName)
			}
		} else if grResult != nil && grResult.Action == "log" {
			c.Set("guardrail_triggered", true)
			c.Set("guardrail_rule", grResult.RuleName)
		}
	}

	teamID := c.GetInt64("team_id")
	grTriggered, grRule, grTruncated := guardrailContext(c)
	attr := middleware.UsageAttribution(c)
	go func() {
		defer func() { recover() }()
		bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		h.usageSvc.Log(bgCtx, attr.ApplyTo(&service.UsageEntry{
			RouteType:       "playground_audio",
			ModelRequested:  req.Model,
			ModelUsed:       route.ProviderModel,
			ProviderID:      route.ProviderRow.ID,
			TeamID:          teamID,
			OrgID:           orgID,
			StatusCode:      http.StatusOK,
			LatencyMs:       latencyMs,
			FallbackCount:   result.FallbackCount,
			RetryCount:      totalRetries,
			PrecomputedCost: cost,
			// Billed by the second of audio the upstream reports; no duration,
			// no charge and no line.
			Meters:             []service.Meter{service.TranscriptionSecondMeter(resp.Duration, pricing.Price)},
			GuardrailTriggered: grTriggered,
			GuardrailRule:      grRule,
			GuardrailTruncated: grTruncated,
		}))
		if h.latencySvc != nil {
			h.latencySvc.RecordLatency(bgCtx, pn, latencyMs)
		}
	}()

	c.JSON(http.StatusOK, gin.H{
		"data": gin.H{
			"text":     resp.Text,
			"language": resp.Language,
			"duration": resp.Duration,
			"segments": resp.Segments,
			"model":    route.ProviderModel,
			"provider": pn,
			"cost":     cost,
		},
	})
}

// guardResponseCtx applies the configured response-direction budget to a
// playground guardrail check.
func guardResponseCtx(c *gin.Context, svc *guardrail.GuardrailService) (context.Context, context.CancelFunc) {
	ctx := c.Request.Context()
	if svc != nil {
		if budget := svc.ResponseBudgetMs(); budget > 0 {
			return context.WithTimeout(ctx, time.Duration(budget)*time.Millisecond)
		}
	}
	return ctx, func() {}
}
