package admin

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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

// PlaygroundResponsesRequest models the admin playground Responses request.
// Input is polymorphic (string or []item); 3A forwards the body as the console
// wrote it — but for its model, which becomes the upstream model of the route
// that serves it — and 3B translates to internal OpenAI.
type PlaygroundResponsesRequest struct {
	Model              string          `json:"model"`
	Input              json.RawMessage `json:"input"`
	Instructions       string          `json:"instructions,omitempty"`
	MaxOutputTokens    *int            `json:"max_output_tokens,omitempty"`
	PreviousResponseID string          `json:"previous_response_id,omitempty"`
	Stream             bool            `json:"stream,omitempty"`
	Temperature        *float64        `json:"temperature,omitempty"`
	TopP               *float64        `json:"top_p,omitempty"`
}

type pgResponsesRaw struct {
	raw    []byte
	status int
}

// maxUpstreamResponseRead caps upstream Responses body reads (matches the
// provider package's response-size cap).
const maxUpstreamResponseRead = 50 << 20 // 50 MB

// pgRouteSupportsResponses mirrors the gateway dispatch: 3A requires BOTH the
// config flag and the ResponsesProvider interface.
func pgRouteSupportsResponses(r *router.RouteResult) bool {
	if !translator.SupportsResponses(r.ExtraConfig) {
		return false
	}
	_, ok := r.Provider.(provider.ResponsesProvider)
	return ok
}

// Responses exercises the 3A (raw passthrough) / 3B (translation) dispatch for
// the Responses API, for admin interactive testing.
func (h *PlaygroundHandler) Responses(c *gin.Context) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxRequestBody))
	if err != nil {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "failed to read body")
		return
	}
	var req PlaygroundResponsesRequest
	if err := json.Unmarshal(body, &req); err != nil {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "invalid request")
		return
	}
	if req.Model == "" || len(req.Input) == 0 {
		errorResp(c, http.StatusBadRequest, ErrModelRequired, "model and input are required")
		return
	}

	start := time.Now()
	c.Set(playgroundStartKey, start)
	orgID := c.GetInt64("org_id")
	routes, err := h.resolver.Resolve(c.Request.Context(), req.Model, orgID)
	if err != nil || len(routes) == 0 {
		errorResp(c, http.StatusNotFound, ErrNoRouteForModel, fmt.Sprintf("no available route for model: %s", req.Model))
		return
	}

	routes = service.ExpandFallbackRoutes(c.Request.Context(), h.resolver, routes, orgID)

	// Stateful (previous_response_id) requests can only be served by 3A routes.
	if req.PreviousResponseID != "" {
		var onlyA []*router.RouteResult
		for _, r := range routes {
			if pgRouteSupportsResponses(r) {
				onlyA = append(onlyA, r)
			}
		}
		if len(onlyA) == 0 {
			errorResp(c, http.StatusPreconditionFailed, ErrNoRouteForModel, "this model does not support session continuation (previous_response_id)")
			return
		}
		routes = onlyA
	}

	if req.Stream {
		h.responsesStream(c, body, &req, routes, start)
		return
	}
	h.responsesNonStream(c, body, &req, routes, start)
}

func (h *PlaygroundHandler) responsesNonStream(c *gin.Context, rawBody []byte, req *PlaygroundResponsesRequest, routes []*router.RouteResult, start time.Time) {
	config := service.ResolveFallbackConfig(routes)
	engine := h.newFallbackEngine(config)

	result := engine.ExecuteNonStream(c.Request.Context(), routes, func(ctx context.Context, route *router.RouteResult) (any, error) {
		pn := route.Provider.Name()
		if h.activeTracker != nil {
			h.activeTracker.Incr(ctx, pn)
		}
		retryCfg := route.RetryConfig
		if len(routes) > 1 {
			retryCfg.NumRetries = 0
		}
		var resp any
		rr := provider.WithRetry(ctx, retryCfg, h.budget, func(attemptCtx context.Context) error {
			attemptCtx = upstream.WithProviderName(attemptCtx, pn)
			attemptCtx = upstream.WithProviderModel(attemptCtx, route.ProviderModel)
			attemptCtx = upstream.WithProviderBaseURL(attemptCtx, route.ProviderRow.BaseURL)
			if pgRouteSupportsResponses(route) {
				rp := route.Provider.(provider.ResponsesProvider)
				// 3A: the console's bytes as they came, with the model this route serves.
				rc, status, err := rp.Responses(attemptCtx, translator.ResponsesBodyForUpstream(rawBody, req.Model, route.ProviderModel), route.ProviderRow.APIKey)
				if err != nil {
					return err
				}
				defer rc.Close()
				buf, err := io.ReadAll(io.LimitReader(rc, maxUpstreamResponseRead))
				if err != nil {
					return err
				}
				if status >= 400 {
					return fmt.Errorf("upstream responses status %d", status)
				}
				resp = &pgResponsesRaw{raw: buf, status: status}
				return nil
			}
			// 3B
			oaiReq, err := translator.ResponsesToOpenAI(&domain.ResponsesRequest{
				Model: req.Model, Input: req.Input, Instructions: req.Instructions,
				MaxOutputTokens: req.MaxOutputTokens, Temperature: req.Temperature, TopP: req.TopP,
			})
			if err != nil {
				return err
			}
			oaiReq.Model = route.ProviderModel
			oaiResp, err := route.Provider.Chat(attemptCtx, oaiReq, route.ProviderRow.APIKey)
			if err != nil {
				return err
			}
			resp = translator.OpenAIToResponses(oaiResp, req.Model)
			return nil
		})
		if h.activeTracker != nil {
			h.activeTracker.Decr(context.Background(), pn)
		}
		return resp, rr.Err
	})

	if result.FinalError != nil {
		slog.Error("playground: responses failed", "model", req.Model, "error", result.FinalError)
		statusCode := mapPlaygroundErrorStatus(result.FinalError)
		c.JSON(statusCode, gin.H{"error": fmt.Sprintf("responses failed: %v", result.FinalError)})
		return
	}
	route := result.Route
	latency := time.Since(start).Milliseconds()

	switch r := result.Response.(type) {
	case *pgResponsesRaw:
		// The upstream's usage rides the result body; it is billed even when
		// the response-direction guardrail then withholds the body.
		usage, _ := pgResponsesUsageFromPayload(r.raw)
		usage = pgNonStreamUsage(usage, req, r.raw)
		// Response-direction check on the raw body BEFORE it is delivered.
		if h.guardrailSvc != nil && h.guardrailSvc.IsEnabled() && pgResponsesGuardBlocked(c, h.guardrailSvc, req.Model, pgExtractResponsesText(r.raw)) {
			h.logResponsesUsage(c, rawBody, req, route, route.Provider.Name(), latency, result.FallbackCount, 0, nil, usage)
			return
		}
		h.logResponsesUsage(c, rawBody, req, route, route.Provider.Name(), latency, result.FallbackCount, 0, r.raw, usage)
		// As the gateway's passthrough answers its clients: the answer names
		// the model the console asked for, not the one the upstream served.
		c.Data(r.status, "application/json", translator.ResponsesAnswerForClient(r.raw, req.Model))
	case *domain.ResponsesResponse:
		buf, err := json.Marshal(r)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "failed to marshal response"})
			return
		}
		// The translated object carries the chat upstream's usage in the
		// Responses shape (cached reads and cache writes included).
		usage := pgNonStreamUsage(pgResponsesUsageFromTranslated(r, buf), req, buf)
		if h.guardrailSvc != nil && h.guardrailSvc.IsEnabled() && pgResponsesGuardBlocked(c, h.guardrailSvc, req.Model, pgExtractResponsesText(buf)) {
			h.logResponsesUsage(c, rawBody, req, route, route.Provider.Name(), latency, result.FallbackCount, 0, nil, usage)
			return
		}
		h.logResponsesUsage(c, rawBody, req, route, route.Provider.Name(), latency, result.FallbackCount, 0, nil, usage)
		c.JSON(http.StatusOK, r)
	default:
		c.JSON(http.StatusBadGateway, gin.H{"error": "unexpected response type"})
	}
}

func (h *PlaygroundHandler) responsesStream(c *gin.Context, rawBody []byte, req *PlaygroundResponsesRequest, routes []*router.RouteResult, start time.Time) {
	var aRoutes, bRoutes []*router.RouteResult
	for _, r := range routes {
		if pgRouteSupportsResponses(r) {
			aRoutes = append(aRoutes, r)
		} else {
			bRoutes = append(bRoutes, r)
		}
	}

	// 3A raw stream with connect-level fallback.
	for _, route := range aRoutes {
		rp := route.Provider.(provider.ResponsesProvider)
		ctx := upstream.WithProviderName(c.Request.Context(), route.Provider.Name())
		// The relay below drives this stream itself, so it carries the
		// gateway's whole-stream cap here (audit #19).
		ctx, cancel := pgStreamContext(ctx)
		// The console's bytes as they came, with the model this route serves.
		body := translator.ResponsesBodyForUpstream(rawBody, req.Model, route.ProviderModel)
		rc, status, err := rp.Responses(ctx, body, route.ProviderRow.APIKey)
		if err != nil || status >= 400 {
			cancel()
			if rc != nil {
				rc.Close()
			}
			continue
		}
		h.writeStreamHeader(c)
		end := pgCopySSEGuarded(c, rc, h.guardrailSvc, req.Model)
		rc.Close()
		// A stream the guardrail ended — by the relay's own verdict, or by the
		// route's output gate, which fails the relay's writes and cancels the
		// request — is written on its row as such (see pgRefuse).
		if end.refused || (!end.terminal && pgStreamStoppedByOutputGate(c)) {
			pgRefuseStream(c)
		}
		// How the stream ended otherwise, for the row: whole, cut before its
		// terminal event, or abandoned by the client.
		pgStreamEnded(c, end.terminal, end.clientGone)
		if !end.terminal && !end.settled {
			// The stream stopped short of its terminal event while the client
			// was still listening; it gets an event naming the cause instead
			// of a silent close (audit #19).
			if ctx.Err() != nil && c.Request.Context().Err() == nil {
				// The cap ended the stream.
				pgStreamError(c, "stream exceeded maximum duration")
			} else {
				pgStreamError(c, "upstream stream ended before completion")
			}
		}
		cancel()
		// The relay copied the stream through unread; the usage of its terminal
		// response.completed event is stashed on the request context.
		completed, _ := c.Get(responsesCompletedKey)
		payload, _ := completed.([]byte)
		usage, _ := pgResponsesUsageFromPayload(payload)
		if !usage.measured {
			// The usage is read off the terminal event. A stream that stopped
			// before it — cut by the upstream, given up by the client, or
			// stopped by the output gate — reported none, and the turn is
			// estimated (see pgEstimatedUsage).
			usage = pgEstimatedUsage(req, &end.output)
		}
		latencyMs := time.Since(start).Milliseconds()
		// The console is told what the turn took as the chat stream tells it:
		// for a stream that ran to its terminal event, and for one that broke
		// off — after the event that says so. Not when the guardrail ended the
		// stream, and not when nobody is listening any more. A blank line goes
		// first, so that the event stands on its own even when the upstream's
		// last line was cut before its own blank line.
		if !end.refused && !end.clientGone {
			h.writeGatewayEvent(c, "\n\n"+responsesUsageBlock(c, latencyMs, route.Provider.Name(), usage))
		}
		h.logResponsesUsage(c, rawBody, req, route, route.Provider.Name(), latencyMs, 0, 0, nil, usage)
		return
	}

	if len(bRoutes) == 0 {
		errorResp(c, http.StatusBadGateway, ErrNoRouteForModel, "no streaming responses provider available")
		return
	}
	config := service.ResolveFallbackConfig(bRoutes)
	engine := h.newFallbackEngine(config)
	builder := translator.NewResponsesStreamBuilder("", req.Model)

	res := engine.ExecuteStream(c.Request.Context(), bRoutes, func(ctx context.Context, route *router.RouteResult) (<-chan domain.SSEChunk, error) {
		oaiReq, err := translator.ResponsesToOpenAI(&domain.ResponsesRequest{
			Model: req.Model, Input: req.Input, Instructions: req.Instructions,
			MaxOutputTokens: req.MaxOutputTokens, Temperature: req.Temperature, TopP: req.TopP,
		})
		if err != nil {
			return nil, err
		}
		oaiReq.Model = route.ProviderModel
		oaiReq.Stream = true
		// Without stream_options.include_usage an OpenAI-protocol upstream sends
		// no usage frame, and the stream would be billed as unmeasured.
		if oaiReq.StreamOptions == nil {
			oaiReq.StreamOptions = &domain.StreamOptions{IncludeUsage: true}
		}
		return route.Provider.StreamChat(ctx, oaiReq, route.ProviderRow.APIKey)
	})
	if res.FinalError != nil {
		errorResp(c, http.StatusBadGateway, ErrNoRouteForModel, fmt.Sprintf("responses stream failed: %v", res.FinalError))
		return
	}
	route := res.Route
	if res.CancelStream != nil {
		defer res.CancelStream()
	}
	h.writeStreamHeader(c)

	// Strict mode: buffer every event (bytes and event count capped) and run
	// the final check BEFORE anything is released. Window mode: emit as it
	// arrives and still run the end-of-stream check for observability —
	// already-emitted window content is not retractable (documented tradeoff).
	strict := h.guardrailSvc != nil && h.guardrailSvc.IsEnabled() && h.guardrailSvc.StreamModeFor(c.Request.Context()) == "strict"
	var held []string
	var text strings.Builder
	heldBytes, heldEvents := 0, 0
	overflow := false
	clientGone := false
	emit := func(events []domain.ResponsesEvent) {
		flusher, _ := c.Writer.(http.Flusher)
		for _, ev := range events {
			data, err := json.Marshal(ev.Payload)
			if err != nil {
				continue
			}
			text.WriteString(pgExtractResponsesText(data))
			block := fmt.Sprintf("event: %s\ndata: %s\n\n", ev.Type, data)
			if strict {
				held = append(held, block)
				heldBytes += len(block)
				heldEvents++
				if heldBytes > h.guardrailSvc.StrictMaxBytes() || heldEvents > h.guardrailSvc.StrictMaxEvents() {
					overflow = true
				}
				continue
			}
			if _, werr := c.Writer.WriteString(block); werr != nil {
				clientGone = true
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if !strict && len(events) > 0 {
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
	capFail := func() {
		// The guardrail ended the stream; the row says so (see pgRefuse).
		pgRefuseStream(c)
		c.Set("guardrail_triggered", true)
		c.Set("guardrail_rule", "guardrail_stream_cap")
		fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", `{"type":"guardrail_blocked","message":"streamed response exceeds strict-mode guardrail buffer limit"}`)
		if f, _ := c.Writer.(http.Flusher); f != nil {
			f.Flush()
		}
	}

	emit(builder.Start())
	// What the translated stream captured so far. Usage frames are merged
	// field-wise (a frame may report only part of the counts), and the usage
	// chunk is the chat upstream's last message, so a stream cut before it
	// bills nothing.
	var lastChunkUsage *domain.OpenAIChunkUsage
	usageSeen := false
	streamUsage := func() pgResponsesUsage {
		if !usageSeen {
			return pgResponsesUsage{}
		}
		return pgResponsesUsageFromChunkUsage(lastChunkUsage)
	}
	// The output the upstream produced so far, for the turn a stream the
	// output gate stops leaves no usage frame for (pgEstimatedUsage).
	var outputTally token.Tally
	var finishReason string
	completed := false
	for chunk := range res.StreamCh {
		if chunk.Done {
			completed = true
			break
		}
		if ctxErr := c.Request.Context().Err(); ctxErr != nil {
			// Client disconnected — stop pulling the upstream stream (it would
			// otherwise keep generating and burning provider quota).
			clientGone = true
			break
		}
		if chunk.Chunk != nil {
			if len(chunk.Chunk.Choices) > 0 && chunk.Chunk.Choices[0].FinishReason != nil {
				finishReason = *chunk.Chunk.Choices[0].FinishReason
			}
			if chunk.Chunk.Usage != nil {
				lastChunkUsage = domain.MergeChunkUsage(lastChunkUsage, chunk.Chunk.Usage)
				usageSeen = true
			}
			// The first token is timed as the delta reaches the gateway, before
			// the gate holds it back or the client is written to.
			if len(chunk.Chunk.Choices) > 0 && translator.StreamDeltaWrote(chunk.Chunk.Choices[0].Delta) {
				notePlaygroundFirstToken(c)
			}
			// Counted as it arrives, for the same reason: the output gate may
			// refuse the very event this delta becomes.
			if len(chunk.Chunk.Choices) > 0 {
				pgTallyDelta(&outputTally, chunk.Chunk.Choices[0].Delta)
			}
			emit(builder.Next(chunk.Chunk))
		}
		if clientGone || overflow {
			break
		}
	}
	// A client that left without the loop noticing: the relay stops with the
	// request, so the stream can end before the loop's own check runs.
	if !completed && c.Request.Context().Err() != nil {
		clientGone = true
	}
	// turnUsage is the turn for the row: what the upstream's usage frames
	// reported or — its usage frame is its last message, and this stream ended
	// before it — an estimate (pgEstimatedUsage), as the gateway's /v1/responses
	// books a turn it has no usage for.
	turnUsage := func() pgResponsesUsage {
		usage := streamUsage()
		if !usage.measured {
			usage = pgEstimatedUsage(req, &outputTally)
		}
		return usage
	}
	if clientGone {
		if pgStreamStoppedByOutputGate(c) {
			// The route's output gate stopped the stream where it was written and
			// cancelled the request (incremental mode); the loop took that for a
			// client that left. The upstream generated up to there: the turn goes
			// on the ledger with the guardrail named, and is booked like any
			// refused answer.
			pgRefuseStream(c)
			slog.Info("playground: responses stream stopped by the output guardrail", "model", req.Model)
			h.logResponsesUsage(c, rawBody, req, route, route.Provider.Name(), time.Since(start).Milliseconds(), 0, 0, nil, turnUsage())
			return
		}
		// The client went away. The upstream generated up to there all the same:
		// the turn is on the ledger and booked, as a gateway stream a client
		// abandoned is, and the row says how the stream ended.
		pgStreamEnded(c, false, true)
		slog.Debug("playground: client disconnected during responses stream")
		h.logResponsesUsage(c, rawBody, req, route, route.Provider.Name(), time.Since(start).Milliseconds(), 0, 0, nil, turnUsage())
		return
	}
	if overflow {
		capFail()
		h.logResponsesUsage(c, rawBody, req, route, route.Provider.Name(), time.Since(start).Milliseconds(), 0, 0, nil, turnUsage())
		return
	}
	// The provider closes the channel without a Done chunk when the upstream
	// was cut off — stalled, reset, capped, or an error frame mid-stream.
	// Finishing such a stream would dress a partial answer up as a complete
	// one; the client is told the stream was interrupted instead (audit #19).
	if !completed {
		pgStreamEnded(c, false, false)
		pgStreamError(c, "upstream stream interrupted")
		// The console still gets what the turn took, as the chat stream tells
		// it for a stream that broke off — after the event that says so.
		latencyMs := time.Since(start).Milliseconds()
		h.writeGatewayEvent(c, responsesUsageBlock(c, latencyMs, route.Provider.Name(), turnUsage()))
		h.logResponsesUsage(c, rawBody, req, route, route.Provider.Name(), latencyMs, 0, 0, nil, turnUsage())
		return
	}
	emit(builder.Finish(lastChunkUsage.ToUsage(), finishReason, req.Model))
	// The usage event goes before [DONE]. Under a strict guardrail it is held
	// with everything else, and withheld with it when the guardrail refuses.
	// Under incremental inspection it follows the terminal event, so it takes
	// the gateway's way round the relay (writeGatewayEvent).
	doneBlock := responsesUsageBlock(c, time.Since(start).Milliseconds(), route.Provider.Name(), turnUsage()) + "data: [DONE]\n\n"
	if strict {
		held = append(held, doneBlock)
	} else {
		h.writeGatewayEvent(c, doneBlock)
	}
	if h.guardrailSvc != nil && h.guardrailSvc.IsEnabled() && h.guardrailSvc.StreamModeFor(c.Request.Context()) != "incremental" {
		grCtx, grCancel := guardResponseCtx(c, h.guardrailSvc)
		grResult, grErr := h.guardrailSvc.Check(grCtx, &guardrail.CheckRequest{Content: text.String(), Direction: guardrail.DirectionResponse, Model: req.Model, OrgID: c.GetInt64("org_id"), TeamID: c.GetInt64("team_id")})
		grCancel()
		if grErr != nil {
			if h.guardrailSvc.IsFailOpen() {
				slog.Warn("playground: responses stream guardrail check failed, fail-open", "error", grErr)
			} else {
				// Fail-closed: the strict buffer must NOT be released and the
				// stream terminates with a guardrail error.
				slog.Error("playground: responses stream guardrail check failed", "error", grErr)
				pgRefuseStream(c)
				c.Set("guardrail_triggered", true)
				c.Set("guardrail_rule", "guardrail_unavailable")
				fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", `{"type":"guardrail_error","message":"guardrail service unavailable"}`)
				if f, _ := c.Writer.(http.Flusher); f != nil {
					f.Flush()
				}
				h.logResponsesUsage(c, rawBody, req, route, route.Provider.Name(), time.Since(start).Milliseconds(), 0, 0, nil, turnUsage())
				return
			}
		}
		if grResult != nil && grResult.Truncated {
			c.Set("guardrail_truncated", true)
		}
		if grErr == nil && grResult != nil && (grResult.Blocked || (strict && grResult.Action == "mask")) {
			// Strict: nothing was released — withhold the buffer and emit only
			// the guardrail error. Window: content already emitted; the error
			// event still terminates the stream for the client.
			pgRefuseStream(c)
			c.Set("guardrail_triggered", true)
			c.Set("guardrail_rule", grResult.RuleName)
			fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", `{"type":"guardrail_blocked","message":"blocked by guardrail"}`)
			if f, _ := c.Writer.(http.Flusher); f != nil {
				f.Flush()
			}
			h.logResponsesUsage(c, rawBody, req, route, route.Provider.Name(), time.Since(start).Milliseconds(), 0, 0, nil, turnUsage())
			return
		}
		if grErr == nil && grResult != nil && grResult.Action == "log" {
			c.Set("guardrail_triggered", true)
			c.Set("guardrail_rule", grResult.RuleName)
		}
	}
	if strict {
		flusher, _ := c.Writer.(http.Flusher)
		for _, block := range held {
			c.Writer.WriteString(block)
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	// The upstream's terminal marker arrived and the answer went out whole.
	pgStreamEnded(c, true, false)
	h.logResponsesUsage(c, rawBody, req, route, route.Provider.Name(), time.Since(start).Milliseconds(), 0, 0, nil, turnUsage())
}

func (h *PlaygroundHandler) writeStreamHeader(c *gin.Context) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Status(http.StatusOK)
}

func pgWriteEvents(c *gin.Context, events []domain.ResponsesEvent) {
	flusher, _ := c.Writer.(http.Flusher)
	for _, ev := range events {
		data, err := json.Marshal(ev.Payload)
		if err != nil {
			continue
		}
		fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", ev.Type, data)
	}
	if flusher != nil {
		flusher.Flush()
	}
}

// responsesUsageBlock is the usage event a playground Responses stream ends
// with — the chat stream's {"type":"usage"} event, on a data: line of its own:
// the tokens the upstream reported, how long the turn took, how long its first
// token was, and the provider that served it. The console reads a relayed
// stream unread, so this is the one place it learns what only the gateway
// measures. latencyMs is taken when the stream ends; first_token_ms is null
// when nothing the model wrote arrived.
func responsesUsageBlock(c *gin.Context, latencyMs int64, providerName string, usage pgResponsesUsage) string {
	data, _ := json.Marshal(map[string]any{
		"type": "usage",
		"data": map[string]any{
			"input":          usage.inputTokens,
			"output":         usage.outputTokens,
			"latency_ms":     latencyMs,
			"first_token_ms": nullableMs(playgroundFirstTokenMs(c)),
			"provider":       providerName,
		},
	})
	return "data: " + string(data) + "\n\n"
}

// gatewayEventWriter is implemented by the response writer that incremental
// stream inspection installs: a frame the gateway itself produces is not
// upstream content, and goes straight to the client.
type gatewayEventWriter interface {
	WriteGatewayEvent(string) (int, error)
}

// writeGatewayEvent sends a frame the gateway itself produces — the console's
// usage block, with [DONE] after it on the translated path — and flushes it.
// A write that fails means nobody is listening; nothing else is done about it.
//
// The block is written after the upstream's stream is over. Under incremental
// stream inspection the relay refuses any data after the terminal event: it
// took this block for a broken upstream stream and closed every console
// Responses stream with "stream inspection failed" (2026-12-26, when the block
// was added, to 2026-12-28). So the block does not go through the relay.
func (h *PlaygroundHandler) writeGatewayEvent(c *gin.Context, block string) {
	var err error
	if g, ok := c.Writer.(gatewayEventWriter); ok {
		_, err = g.WriteGatewayEvent(block)
	} else {
		_, err = c.Writer.WriteString(block)
	}
	if err != nil {
		return
	}
	if f, _ := c.Writer.(http.Flusher); f != nil {
		f.Flush()
	}
}

// pgMaxSSELineBytes caps one SSE line in the passthrough relay — a hostile or
// broken upstream streaming without newlines must not grow a single string
// without bound (matches the 4MB scanner cap used by the provider readers).
const pgMaxSSELineBytes = 4 << 20

// pgStreamContext applies the gateway's whole-stream cap (server.
// stream_max_duration) when one is configured.
func pgStreamContext(parent context.Context) (context.Context, context.CancelFunc) {
	if max := service.StreamMaxDuration(); max > 0 {
		return context.WithTimeout(parent, max)
	}
	return context.WithCancel(parent)
}

// pgStreamError terminates the relayed stream on the client side.
func pgStreamError(c *gin.Context, message string) {
	fmt.Fprintf(c.Writer, "event: error\ndata: {\"type\":\"stream_error\",\"message\":\"%s\"}\n\n", message)
	if flusher, _ := c.Writer.(http.Flusher); flusher != nil {
		flusher.Flush()
	}
}

// pgIdleWatchdog hands the relay a reader over rc that is closed once no
// bytes have arrived for idle. Without it a connected-but-silent upstream
// parks the relay — one goroutine and one upstream connection — for as long
// as the client stays connected (audit #19). cut tells the relay whether the
// watchdog, rather than the upstream, ended the stream; stop must be called
// when reading ends so the watchdog goroutine exits at once.
func pgIdleWatchdog(rc io.ReadCloser, idle time.Duration) (source io.Reader, cut *atomic.Bool, stop func()) {
	cut = &atomic.Bool{}
	lastRead := &atomic.Int64{}
	lastRead.Store(time.Now().UnixNano())
	done := make(chan struct{})
	go func() {
		timer := time.NewTimer(idle)
		defer timer.Stop()
		for {
			select {
			case <-done:
				return
			case <-timer.C:
				remaining := idle - time.Since(time.Unix(0, lastRead.Load()))
				if remaining > 0 {
					timer.Reset(remaining)
					continue
				}
				cut.Store(true)
				slog.Warn("playground: responses stream stalled, closing upstream", "idle_timeout", idle.String())
				rc.Close() // unblocks the relay's read
				return
			}
		}
	}()
	var once sync.Once
	return &pgActivityReader{rc: rc, lastRead: lastRead}, cut, func() { once.Do(func() { close(done) }) }
}

// pgActivityReader stamps every read that returned bytes.
type pgActivityReader struct {
	rc       io.ReadCloser
	lastRead *atomic.Int64
}

func (r *pgActivityReader) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	if n > 0 {
		r.lastRead.Store(time.Now().UnixNano())
	}
	return n, err
}

// pgCopySSEGuarded relays upstream SSE with response-direction guardrail
// checks. Strict mode buffers all lines (byte and event caps, comments/blank
// lines count toward bytes) and releases them only after the final check;
// window mode passes through and end-checks for observability.
//
// The relay drives the stream itself, so it also bounds it: lines are read
// in slices and cut off at pgMaxSSELineBytes as they arrive, and an upstream
// that falls silent for the gateway's stream idle timeout is closed and
// reported with a stream_error event.
//
// model is the model the console asked for. The guardrail checks are made in
// its name, and an event that names the upstream's model — the one the mapping
// serves the request under — is relayed naming this one instead, as the
// gateway's passthrough answers its clients (pgAnswerLineForClient).
//
// It returns how the relay left the client's stream: whether the upstream
// reached its terminal event; whether the stream already ended with an event
// of the relay's own — the guardrail's verdict, or a line over the cap; and
// whether nobody is listening. A stream that fell short of its terminal event
// is for the caller to close — it knows the cause.
func pgCopySSEGuarded(c *gin.Context, rc io.ReadCloser, svc *guardrail.GuardrailService, model string) pgRelayEnd {
	strict := svc != nil && svc.IsEnabled() && svc.StreamModeFor(c.Request.Context()) == "strict"
	flusher, _ := c.Writer.(http.Flusher)
	var cut *atomic.Bool
	source := io.Reader(rc)
	if idle := provider.StreamIdleTimeout(); idle > 0 {
		var stop func()
		source, cut, stop = pgIdleWatchdog(rc, idle)
		defer stop()
	}
	br := bufio.NewReaderSize(source, 64<<10)
	var held []string
	var text strings.Builder
	// What the upstream produced, event by event, for the estimate of a turn
	// the output gate leaves no usage for (pgEstimatedUsage).
	var seen token.Tally
	// finish is how the relay returns: with what it saw of the upstream's output,
	// for the estimate of a turn it reports no usage for (pgEstimatedUsage).
	finish := func(end pgRelayEnd) pgRelayEnd {
		end.output = seen
		return end
	}
	heldBytes, heldEvents := 0, 0
	maxBytes, maxEvents := int(^uint(0)>>1), int(^uint(0)>>1)
	if strict {
		maxBytes = svc.StrictMaxBytes()
		maxEvents = svc.StrictMaxEvents()
	}
	overflow := false
	clientGone := false
	interrupted := false // the idle watchdog closed the upstream
	terminal := false    // the upstream sent response.completed / incomplete / failed
	// A line is assembled from buffer-sized slices and dropped as soon as it
	// outgrows the cap, so an unterminated one is never buffered whole.
	var pending []byte
	tooLong := func(size int) {
		slog.Warn("playground: upstream SSE line exceeds cap, aborting relay",
			"line_bytes", size, "cap", pgMaxSSELineBytes)
		pgStreamError(c, "upstream stream line exceeds size limit")
	}
	for {
		slice, err := br.ReadSlice('\n')
		if len(pending)+len(slice) > pgMaxSSELineBytes {
			tooLong(len(pending) + len(slice))
			return finish(pgRelayEnd{settled: true})
		}
		if err == bufio.ErrBufferFull {
			pending = append(pending, slice...)
			continue
		}
		line := string(slice)
		if len(pending) > 0 {
			line = string(append(pending, slice...))
			pending = nil
		}
		line = pgAnswerLineForClient(line, model)
		if line != "" {
			if strict {
				held = append(held, line)
				heldBytes += len(line)
				if data, ok := pgSSEData(line); ok {
					heldEvents++
					pgNoteFirstToken(c, data)
					text.WriteString(pgExtractResponsesText(data))
					// Counted here too: a held stream that breaks off before its
					// terminal event is estimated on what the relay saw.
					seen.Add(pgExtractResponsesText(data))
					terminal = terminal || pgNoteTerminal(c, data)
				}
				if heldBytes > maxBytes || heldEvents > maxEvents {
					overflow = true
				}
			} else {
				// The first token is timed as its event reaches the gateway,
				// before the client is written to.
				data, hasData := pgSSEData(line)
				pgNoteFirstToken(c, data)
				// The text is counted as its event arrives, before the client
				// is written to: the output gate may refuse this very line,
				// and the upstream produced it all the same.
				if hasData {
					seen.Add(pgExtractResponsesText(data))
				}
				if _, werr := c.Writer.WriteString(line); werr != nil {
					// Client disconnected — stop pulling the upstream (it would
					// keep burning provider quota until EOF).
					clientGone = true
					break
				}
				if flusher != nil {
					flusher.Flush()
				}
				if hasData {
					text.WriteString(pgExtractResponsesText(data))
					terminal = terminal || pgNoteTerminal(c, data)
				}
			}
		}
		if err != nil || overflow {
			if err != nil && cut != nil && cut.Load() {
				interrupted = true
			}
			break
		}
		if ctxErr := c.Request.Context().Err(); ctxErr != nil {
			clientGone = true
			break
		}
	}
	if interrupted {
		slog.Debug("playground: responses stream ended by the idle watchdog")
	}
	// A client that left while the relay waited on the upstream shows up only
	// as the upstream's read failing: the cancelled request closed it. Window
	// mode holds nothing, so the stream is over for that reason alone — named
	// so on the row, and the end-check is skipped: on a cancelled request it
	// could only fail closed, and read as the guardrail's doing.
	if !strict && !clientGone && c.Request.Context().Err() != nil {
		clientGone = true
	}
	if clientGone && !strict {
		// Window mode: nothing is held, the client is gone — stop writing and
		// skip the end-check. Strict mode must NOT return here: its buffer is
		// still unverified, and the cancelled request context routes the final
		// guardrail check into the fail-closed branch (guardrail_error event).
		if pgStreamStoppedByOutputGate(c) {
			// The route's output gate stopped the stream where it was written
			// (incremental mode) and cancelled the request; the caller writes
			// the turn on its row with what the relay saw.
			slog.Info("playground: responses stream stopped by the output guardrail", "model", model)
		} else {
			slog.Debug("playground: client disconnected during responses stream relay")
		}
		return finish(pgRelayEnd{settled: true, clientGone: true})
	}
	if overflow {
		c.Set("guardrail_triggered", true)
		c.Set("guardrail_rule", "guardrail_stream_cap")
		fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", `{"type":"guardrail_blocked","message":"streamed response exceeds strict-mode guardrail buffer limit"}`)
		if flusher != nil {
			flusher.Flush()
		}
		return finish(pgRelayEnd{settled: true, refused: true})
	}
	if svc == nil || !svc.IsEnabled() || svc.StreamModeFor(c.Request.Context()) == "incremental" {
		if interrupted {
			pgStreamError(c, "upstream stream stalled")
		}
		return finish(pgRelayEnd{terminal: terminal, settled: interrupted})
	}
	grCtx, grCancel := guardResponseCtx(c, svc)
	grResult, grErr := svc.Check(grCtx, &guardrail.CheckRequest{Content: text.String(), Direction: guardrail.DirectionResponse, Model: model, OrgID: c.GetInt64("org_id"), TeamID: c.GetInt64("team_id")})
	grCancel()
	if grErr != nil {
		if svc.IsFailOpen() {
			slog.Warn("playground: responses stream guardrail check failed, fail-open", "error", grErr)
		} else {
			// Fail-closed: withhold the strict buffer entirely — zero
			// unverified content is released.
			slog.Error("playground: responses stream guardrail check failed", "error", grErr)
			c.Set("guardrail_triggered", true)
			c.Set("guardrail_rule", "guardrail_unavailable")
			fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", `{"type":"guardrail_error","message":"guardrail service unavailable"}`)
			if flusher != nil {
				flusher.Flush()
			}
			return finish(pgRelayEnd{settled: true, refused: true})
		}
	}
	if grResult != nil && grResult.Truncated {
		c.Set("guardrail_truncated", true)
	}
	if grErr == nil && grResult != nil && (grResult.Blocked || (strict && grResult.Action == "mask")) {
		c.Set("guardrail_triggered", true)
		c.Set("guardrail_rule", grResult.RuleName)
		if strict {
			// Nothing was released: withhold the buffer, emit only the error.
			fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", `{"type":"guardrail_blocked","message":"blocked by guardrail"}`)
			if flusher != nil {
				flusher.Flush()
			}
			return finish(pgRelayEnd{settled: true, refused: true})
		}
		// Window mode: content already emitted; terminate with the error.
		fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", `{"type":"guardrail_blocked","message":"blocked by guardrail"}`)
		if flusher != nil {
			flusher.Flush()
		}
		return finish(pgRelayEnd{settled: true, refused: true})
	}
	if grErr == nil && grResult != nil && grResult.Action == "log" {
		c.Set("guardrail_triggered", true)
		c.Set("guardrail_rule", grResult.RuleName)
	}
	if strict {
		for _, block := range held {
			c.Writer.WriteString(block)
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	if interrupted {
		pgStreamError(c, "upstream stream stalled")
	}
	// Strict mode does not return early on a client that left (see above): the
	// checked buffer is released all the same, and the caller is told nobody is
	// listening.
	return finish(pgRelayEnd{terminal: terminal, settled: interrupted, clientGone: clientGone})
}

// pgRelayEnd says how pgCopySSEGuarded left the client's stream.
type pgRelayEnd struct {
	terminal bool // the upstream sent response.completed / incomplete / failed
	settled  bool // the stream already ended with an event of the relay's own, or nobody is listening
	// refused says the guardrail ended the stream: a block, a check that
	// failed closed, or the strict buffer overflowing. The console is not
	// told what such a turn took — as the chat stream is not.
	refused bool
	// clientGone says nobody is listening any more.
	clientGone bool
	// output tallies the text the upstream produced as its events arrived —
	// the output estimate of a turn the gate stopped before its usage
	// (pgEstimatedUsage). Set where clientGone is.
	output token.Tally
}

// pgSSETerminal reports whether a data: payload is the event that ends a
// Responses stream. A stream that closes without one was cut short, not
// finished.
func pgSSETerminal(data []byte) bool {
	return pgSSEEventType(data) != ""
}

// pgSSEEventType returns the type of a data: payload when it is one of the
// terminal Responses events, "" otherwise.
func pgSSEEventType(data []byte) string {
	var ev struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return ""
	}
	switch ev.Type {
	case "response.completed", "response.incomplete", "response.failed":
		return ev.Type
	}
	return ""
}

// pgNoteTerminal marks a data: payload that ends the stream and, when it is a
// terminal event that carries usage (response.completed, or the
// response.incomplete emitted at max_output_tokens / content filter), keeps
// the payload on the request context: it carries the authoritative usage of a
// stream the relay copies through unread.
func pgNoteTerminal(c *gin.Context, data []byte) bool {
	switch pgSSEEventType(data) {
	case "":
		return false
	case "response.completed", "response.incomplete":
		c.Set(responsesCompletedKey, data)
	}
	return true
}

// pgNoteFirstToken notes the model's first writing of a passthrough stream
// (see notePlaygroundFirstToken): what the event streams or completes as text,
// or the name the model gave a call item being added. The stream's bookkeeping
// — created, in_progress, empty items and parts — is not a token.
func pgNoteFirstToken(c *gin.Context, data []byte) {
	if _, arrived := c.Get(playgroundFirstTokenKey); arrived {
		return
	}
	var ev struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &ev) == nil && translator.ResponsesEventWrote(ev.Type, data) {
		notePlaygroundFirstToken(c)
	}
}

// pgSSEData returns the JSON payload of a "data:" SSE line.
func pgSSEData(line string) ([]byte, bool) {
	if !strings.HasPrefix(line, "data:") {
		return nil, false
	}
	payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	if payload == "" || payload == "[DONE]" {
		return nil, false
	}
	return []byte(payload), true
}

// pgAnswerLineForClient gives one relayed line as the console is to receive
// it. An event that names a model in its response object — created,
// in_progress, completed, the other endings — is relayed naming the model the
// console asked for instead of the upstream's, the way the gateway's
// passthrough answers its clients (translator.ResponsesEventForClient); the
// line's framing stays the upstream's. A line that is not such an event, or
// already names clientModel, is returned as it is.
func pgAnswerLineForClient(line, clientModel string) string {
	data, ok := pgSSEData(line)
	if !ok {
		return line
	}
	var ev struct {
		Response struct {
			Model string `json:"model"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &ev) != nil || ev.Response.Model == "" || ev.Response.Model == clientModel {
		return line
	}
	at := strings.Index(line, string(data))
	if at < 0 {
		return line
	}
	return line[:at] + string(translator.ResponsesEventForClient(data, clientModel)) + line[at+len(data):]
}

// pgResponsesGuardBlocked runs the response-direction check for a non-stream
// playground Responses body. It reports whether the body must NOT be
// delivered: policy block, or a mask that cannot be applied field-safely to
// the structured body (controlled rejection, never degrade to forwarding the
// original). log hits and partial coverage only set observability flags.
//
// A refusal is answered here and noted on the request for the usage row the
// caller then writes (pgRefuse): the status and the message the console gets.
func pgResponsesGuardBlocked(c *gin.Context, svc *guardrail.GuardrailService, model, text string) bool {
	if text == "" {
		return false
	}
	grCtx, grCancel := guardResponseCtx(c, svc)
	defer grCancel()
	grResult, grErr := svc.Check(grCtx, &guardrail.CheckRequest{Content: text, Direction: guardrail.DirectionResponse, Model: model, OrgID: c.GetInt64("org_id"), TeamID: c.GetInt64("team_id")})
	if grErr != nil {
		// Check only returns an error when it could not verify AND policy is
		// fail-closed (fail-open is absorbed inside the service). Mirror the
		// /v1 handlers: reject rather than deliver unverified content.
		if svc.IsFailOpen() {
			slog.Warn("playground: responses guardrail check failed, fail-open", "error", grErr)
			return false
		}
		slog.Error("playground: responses guardrail check failed", "error", grErr)
		c.Set("guardrail_triggered", true)
		c.Set("guardrail_rule", "guardrail_unavailable")
		// Refused, with the status and the message the console is answered:
		// the row the caller writes says so (see pgRefuse).
		const message = "guardrail service unavailable"
		pgRefuse(c, http.StatusServiceUnavailable, message)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"type": "guardrail_error", "message": message}})
		return true
	}
	if grResult == nil {
		return false
	}
	if grResult.Truncated {
		c.Set("guardrail_truncated", true)
	}
	if grResult.Blocked {
		c.Set("guardrail_triggered", true)
		c.Set("guardrail_rule", grResult.RuleName)
		reason := "blocked by guardrail"
		if grResult.Reason != "" {
			reason = grResult.Reason
		}
		pgRefuse(c, http.StatusBadRequest, reason)
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"type": "guardrail_blocked", "message": reason}})
		return true
	}
	if grResult.Action == "mask" {
		// Whole-string MaskedContent cannot be written back into the
		// structured Responses body field-safely — refuse rather than leak.
		c.Set("guardrail_triggered", true)
		c.Set("guardrail_rule", grResult.RuleName)
		const message = "guardrail mask could not be applied safely"
		pgRefuse(c, http.StatusBadRequest, message)
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"type": "guardrail_blocked", "message": message}})
		return true
	}
	if grResult.Action == "log" {
		c.Set("guardrail_triggered", true)
		c.Set("guardrail_rule", grResult.RuleName)
	}
	return false
}

// pgExtractResponsesText collects output-bearing string leaves from a
// Responses JSON payload (non-stream body or one SSE event), aligned with the
// gateway Responses gate's event family: text/arguments deltas,
// output_text.done / reasoning_text.done (top-level text),
// function_call_arguments.done (top-level arguments, canonicalized),
// content_part.done (part.text), output_item.done (item),
// response.completed (response.output), plus the non-stream body shape
// (output[] items with content[] parts and reasoning summary[] parts).
func pgExtractResponsesText(payload []byte) string {
	var root map[string]any
	if err := json.Unmarshal(payload, &root); err != nil {
		return ""
	}
	var sb strings.Builder
	if d, ok := root["delta"].(string); ok {
		sb.WriteString(d)
	}
	if a, ok := root["arguments"].(string); ok && a != "" {
		sb.WriteString(pgCanonicalJSON(a))
	}
	if s, ok := root["text"].(string); ok {
		sb.WriteString(s)
	}
	if part, ok := root["part"].(map[string]any); ok {
		if s, ok := part["text"].(string); ok {
			sb.WriteString(s)
		}
	}
	if item, ok := root["item"].(map[string]any); ok {
		pgWalkResponsesItem(item, &sb)
	}
	if resp, ok := root["response"].(map[string]any); ok {
		if out, ok := resp["output"].([]any); ok {
			pgWalkResponsesItems(out, &sb)
		}
		if cont, ok := resp["content"].([]any); ok {
			pgWalkResponsesContent(cont, &sb)
		}
	}
	if out, ok := root["output"].([]any); ok {
		pgWalkResponsesItems(out, &sb)
	}
	if cont, ok := root["content"].([]any); ok {
		pgWalkResponsesContent(cont, &sb)
	}
	return sb.String()
}

func pgWalkResponsesItems(items []any, sb *strings.Builder) {
	for _, it := range items {
		if m, ok := it.(map[string]any); ok {
			pgWalkResponsesItem(m, sb)
		}
	}
}

// pgWalkResponsesItem extracts one output item's checkable leaves: tool
// arguments (canonicalized so \uXXXX escapes are detected decoded), message
// content text, reasoning summary text, and nested output items.
func pgWalkResponsesItem(m map[string]any, sb *strings.Builder) {
	if a, ok := m["arguments"].(string); ok && a != "" {
		sb.WriteString(pgCanonicalJSON(a))
	}
	if s, ok := m["text"].(string); ok {
		sb.WriteString(s)
	}
	if cont, ok := m["content"].([]any); ok {
		pgWalkResponsesContent(cont, sb)
	}
	if summ, ok := m["summary"].([]any); ok {
		pgWalkResponsesContent(summ, sb)
	}
	if out, ok := m["output"].([]any); ok {
		pgWalkResponsesItems(out, sb)
	}
}

func pgWalkResponsesContent(parts []any, sb *strings.Builder) {
	for _, p := range parts {
		m, _ := p.(map[string]any)
		if m == nil {
			continue
		}
		if s, ok := m["text"].(string); ok {
			sb.WriteString(s)
		}
	}
}

// pgCanonicalJSON decodes and re-encodes a JSON string value so escaped
// content (\u0043) is checked in decoded form.
func pgCanonicalJSON(raw string) string {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return raw
	}
	if buf, err := json.Marshal(v); err == nil {
		return string(buf)
	}
	return raw
}

// logResponsesUsage records one Responses request. usage is what the dispatch
// path captured from the upstream (zero value = nothing was measured); it is
// priced exactly like the gateway's /v1/responses row (see
// priceResponsesUsage). rawResp is the non-stream result body for the content
// log; streams pass none, as before. A refusal the path noted on the request
// (pgRefuse) is written on the row.
func (h *PlaygroundHandler) logResponsesUsage(c *gin.Context, rawBody []byte, req *PlaygroundResponsesRequest, route *router.RouteResult, providerName string, latencyMs int64, fallbackCount, retryCount int, rawResp []byte, usage pgResponsesUsage) {
	// Translate to OpenAI request shape for content logging consistency.
	oaiReq, _ := translator.ResponsesToOpenAI(&domain.ResponsesRequest{
		Model: req.Model, Input: req.Input, Instructions: req.Instructions,
	})
	respSummary := ""
	if len(rawResp) > 0 {
		respSummary = string(rawResp)
	}
	orgID := c.GetInt64("org_id")
	teamID := c.GetInt64("team_id")
	grTriggered, grRule, grTruncated := guardrailContext(c)
	cost, extra := priceResponsesUsage(c, rawBody, route, usage)
	h.logUsage("", orgID, teamID, middleware.UsageAttribution(c), oaiReq, usage.inputTokens, usage.outputTokens, usage.cacheRead, usage.cacheCreation, cost, extra,
		route, providerName, latencyMs, playgroundFirstTokenMs(c), fallbackCount, retryCount, grTriggered, grRule, grTruncated, respSummary, pgRefusalOf(c), pgStreamEndOf(c))
}
