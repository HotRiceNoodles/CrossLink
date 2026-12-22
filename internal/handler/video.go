package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/redis/go-redis/v9"
)

// videoDownloadClient streams remote video content to clients. It applies the
// SSRF-safe dialer (blocks internal/loopback/link-local, DNS-rebinding-safe) and
// refuses redirects to restricted addresses, so a redirecting upstream cannot
// tunnel the gateway to cloud metadata or internal services. No Timeout is set:
// the caller scopes each download via a context deadline.
var videoDownloadClient = &http.Client{
	CheckRedirect: guardrail.BlockInternalRedirect,
	Transport: &http.Transport{
		DialContext:    guardrail.NewSSRFSafeDialer(30 * time.Second),
		DialTLSContext: guardrail.NewSSRFSafeTLSDialer(30*time.Second, nil),
	},
}

type VideoHandler struct {
	taskSvc       *service.VideoTaskService
	resolver      *router.Resolver
	health        *provider.HealthTracker
	usageSvc      *service.UsageService
	activeTracker service.ProviderLoadTracker
	idemCache     *service.IdempotencyCache
	budget        *provider.RetryBudget
	classifier    *service.ErrorClassifier
	guardRDB      *redis.Client           // P3a per-(provider,model) guardrails; nil = disabled
	guardExceed   service.GuardExceedHook // told when a dispatch pushes a cap over; nil = count-only
}

func NewVideoHandler(
	taskSvc *service.VideoTaskService,
	resolver *router.Resolver,
	health *provider.HealthTracker,
	usageSvc *service.UsageService,
	activeTracker service.ProviderLoadTracker,
	idemCache *service.IdempotencyCache,
	budget *provider.RetryBudget,
) *VideoHandler {
	return &VideoHandler{
		taskSvc:       taskSvc,
		resolver:      resolver,
		health:        health,
		usageSvc:      usageSvc,
		activeTracker: activeTracker,
		idemCache:     idemCache,
		budget:        budget,
	}
}

// SetClassifier injects the error classifier used by fallback engines created by this
// handler (NB1 injection chain).
func (h *VideoHandler) SetClassifier(c *service.ErrorClassifier) { h.classifier = c }

// SetGuardRDB injects the Redis client for P3a per-(provider,model) guardrails.
func (h *VideoHandler) SetGuardRDB(rdb *redis.Client) { h.guardRDB = rdb }

// SetGuardExceed injects the hook told when a dispatch pushes a
// per-(provider, model) cap over. nil leaves the counters count-only.
func (h *VideoHandler) SetGuardExceed(fn service.GuardExceedHook) { h.guardExceed = fn }

// CreateVideo handles POST /v1/videos — submits a video generation task.
func (h *VideoHandler) CreateVideo(c *gin.Context) {
	var body []byte
	if cached := middleware.GetBodyBytes(c); cached != nil {
		body = cached
	} else {
		var err error
		body, err = io.ReadAll(io.LimitReader(c.Request.Body, maxRequestBody))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "failed to read body", "type": "invalid_request_error"}})
			return
		}
	}

	var req domain.VideoCreateRequest
	if err := json.Unmarshal(body, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid json", "type": "invalid_request_error"}})
		return
	}

	if req.Prompt == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "prompt is required", "type": "invalid_request_error"}})
		return
	}
	if req.Model == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "model is required", "type": "invalid_request_error"}})
		return
	}

	// Preflight storage check before spending upstream video credits.
	if h.taskSvc != nil {
		if err := h.taskSvc.CheckStorageReady(); err != nil {
			handleVideoError(c, err)
			return
		}
	}

	c.Set("model", req.Model)

	// Extract auth context
	orgID := c.GetInt64("org_id")
	var apiKeyID, teamID int64
	if key := middleware.GetAPIKeyFromContext(c); key != nil {
		apiKeyID = key.ID
		if key.TeamID != nil {
			teamID = *key.TeamID
		}
	}

	// Idempotency check — shared read entry (Phase-1 checklist §6.2): the key
	// space is endpoint-scoped, so a key created on /v1/messages or
	// /v1/chat/completions cannot be replayed here (or vice versa).
	if idemKey := c.GetHeader("X-Idempotency-Key"); idemKey != "" && h.idemCache != nil {
		if cached, verdict, conflictReason := h.idemCache.GetVerified(c.Request.Context(), apiKeyID, idemKey, "/v1/videos", ""); verdict == service.IdemConflict {
			c.Set("skip_call_count", true)
			c.JSON(http.StatusConflict, gin.H{"error": gin.H{"type": "idempotency_conflict", "message": conflictReason}})
			return
		} else if verdict == service.IdemOK {
			c.Set("skip_call_count", true) // idempotent replay: no new upstream work
			c.Data(cached.StatusCode, "application/json", cached.Body)
			return
		}
		// Concurrent-duplicate guard: video task submission is the most
		// expensive thing to accidentally run twice.
		releaseIdem, acquired := h.idemCache.TryAcquire(c.Request.Context(), apiKeyID, idemKey)
		if !acquired {
			c.Set("skip_call_count", true) // rejected before any upstream work
			c.JSON(http.StatusConflict, gin.H{"error": gin.H{
				"type": "invalid_request_error", "message": "idempotency key is currently in use by another request",
			}})
			c.Abort()
			return
		}
		defer releaseIdem()
	}

	// Resolve routes
	routes, err := h.resolver.Resolve(c.Request.Context(), req.Model, orgID)
	if err != nil {
		if errors.Is(err, router.ErrZoneUnavailable) {
			// Pinned to a compute zone with no servable channel there: refused,
			// not sent outside the zone (design §3.3) — 403, never a 404. The
			// message-only body matches the OpenAI route's resolve-error shape.
			c.JSON(resolveErrorStatus(err), gin.H{"error": map[string]string{"message": resolveErrorMessage(err)}})
		} else if errors.Is(err, router.ErrNoActiveProvider) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"message": resolveErrorMessage(err), "type": "server_error"}})
		} else {
			c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"message": "model not found", "type": "invalid_request_error"}})
		}
		return
	}
	// Routing trace (000141): captured synchronously here, before any
	// goroutine — gin.Context dies with the request.
	noteRoutingDecision(c, routes)

	// Filter to VideoProvider routes
	var videoRoutes []*router.RouteResult
	for _, r := range routes {
		if _, ok := r.Provider.(provider.VideoProvider); ok {
			videoRoutes = append(videoRoutes, r)
		}
	}
	if len(videoRoutes) == 0 {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{
			"message": fmt.Sprintf("no video provider available for model '%s'", req.Model),
			"type":    "server_error",
			"code":    "no_video_provider",
		}})
		return
	}

	videoRoutes = service.ExpandFallbackRoutes(c.Request.Context(), h.resolver, videoRoutes, orgID)
	// P3 modality gate (design §5.2): video serves ""|"video".
	if kept, allBlocked := router.FilterRoutesByModality(videoRoutes, "video"); allBlocked {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{
			"message": service.ErrModalityMismatch.Error(),
			"type":    "invalid_request_error",
			"code":    "modality_mismatch",
		}})
		return
	} else {
		videoRoutes = kept
	}
	config := service.ResolveFallbackConfig(videoRoutes)
	engine := service.NewFallbackEngine(h.health, config)
	engine.SetClassifier(h.classifier)

	// Execute with fallback
	var taskResult *domain.VideoTask
	var winningRoute *router.RouteResult
	result := engine.ExecuteNonStream(c.Request.Context(), videoRoutes, func(ctx context.Context, route *router.RouteResult) (any, error) {
		vp := route.Provider.(provider.VideoProvider)
		videoReq := &domain.VideoRequest{
			Prompt:   req.Prompt,
			Model:    route.ProviderModel,
			Duration: req.Seconds,
		}
		// Convert size to aspect ratio (e.g. "1280x720" → "16:9")
		if req.Size != "" {
			videoReq.AspectRatio = sizeToAspectRatio(req.Size)
		}

		pn := route.Provider.Name()
		// P3a: per-(provider,model) guardrail counters (count-only; P4 enforces).
		if h.guardRDB != nil {
			conc, rpm := router.ParseGuardrailConfig(route.ExtraConfig)
			if conc > 0 || rpm > 0 {
				release := service.AcquireDispatchGuard(ctx, h.guardRDB, pn, route.ProviderModel, service.GuardrailConfig{
					Concurrency: conc, RPM: rpm, OnExceed: service.BindGuardExceed(h.guardExceed, c.GetInt64("org_id"), pn, route.ProviderModel),
				})
				defer release()
			}
		}
		if h.activeTracker != nil {
			h.activeTracker.Incr(ctx, pn)
		}
		// Inner-provider retry is disabled for video task submission: the
		// upstream POST creates a non-idempotent billed task, so retrying a
		// timeout (where the upstream may already have accepted the first
		// request) silently creates a duplicate task and double-bills.
		// Cross-provider failover (one attempt per route) still applies; the
		// residual duplicate risk of failover after a lost response is a
		// documented limitation.
		retryCfg := route.RetryConfig
		retryCfg.NumRetries = 0

		var submitErr error
		rr := provider.WithRetry(ctx, retryCfg, h.budget, func(retryCtx context.Context) error {
			taskResult, submitErr = vp.SubmitVideoTask(retryCtx, videoReq, route.ProviderRow.APIKey)
			return submitErr
		})

		if h.activeTracker != nil {
			h.activeTracker.Decr(context.Background(), pn)
		}

		if h.guardRDB != nil {
			service.RecordDispatchOutcome(context.Background(), h.guardRDB, pn, route.ProviderModel, rr.Err)
		}
		if rr.Err != nil {
			return nil, rr.Err
		}
		winningRoute = route
		return taskResult, nil
	})

	if result.FinalError != nil {
		slog.Error("all video providers failed", "model", req.Model, "attempts", len(result.Attempts))
		statusCode := mapProviderErrorStatus(result.FinalError)
		c.JSON(statusCode, gin.H{"error": gin.H{"message": safeProviderError(result.FinalError), "type": "server_error", "code": "provider_error"}})
		return
	}

	task, ok := result.Response.(*domain.VideoTask)
	if !ok || task == nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": "unexpected response type", "type": "server_error"}})
		return
	}

	// Guard against nil winningRoute (defensive)
	if winningRoute == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": "no route selected", "type": "server_error"}})
		return
	}

	// A plan-pool account served the submission: it counts against the
	// account's local windows. The video usage row carries no account id (the
	// task is billed when it completes), so this is where the pool learns of it.
	service.SettlePlanAccount(c.Request.Context(), winningRoute, 0)

	inputPrice := winningRoute.InputPrice

	// Store task mapping via VideoTaskService
	var budgetScopes []service.BudgetScope
	if v, ok := c.Get("budget_scopes"); ok {
		if scopes, ok := v.([]service.BudgetScope); ok {
			budgetScopes = scopes
		}
	}
	gwTaskID, err := h.taskSvc.SubmitTask(c.Request.Context(), service.VideoSubmitParams{
		UpstreamTaskID:  task.TaskID,
		ProviderName:    winningRoute.Provider.Name(),
		APIKey:          winningRoute.ProviderRow.APIKey,
		Model:           task.Model,
		OrgID:           orgID,
		APIKeyID:        apiKeyID,
		TeamID:          teamID,
		PriceMultiplier: readPriceMultiplier(c),
		InputPrice:      inputPrice,
		Prompt:          truncateStr(req.Prompt, 200),
		BudgetScopes:    budgetScopes,
		Attribution:     middleware.UsageAttribution(c),
	})
	if err != nil {
		if errors.Is(err, service.ErrEncryptionNotConfigured) {
			handleVideoError(c, err)
			return
		}
		slog.Error("failed to store video task", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": "failed to store task", "type": "server_error"}})
		return
	}

	// Set context values for downstream middleware
	c.Set("input_price", inputPrice)
	c.Set("provider", winningRoute.Provider.Name())
	c.Set("usage_logged", true)

	// Build OpenAI-format response
	resp := buildVideoResponse(gwTaskID, task, req)

	respBody, err := json.Marshal(resp)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": "failed to marshal response", "type": "server_error"}})
		return
	}

	// Cache idempotency result — endpoint-bound (Phase-1 checklist §6.2)
	if idemKey := c.GetHeader("X-Idempotency-Key"); idemKey != "" && h.idemCache != nil {
		_ = h.idemCache.SetWithBinding(c.Request.Context(), apiKeyID, idemKey, &service.CachedResponse{
			StatusCode: 200,
			Body:       respBody,
		}, service.IdemBinding{Endpoint: "/v1/videos"})
	}

	setFallbackHeaders(c, winningRoute.ProviderModel, result.FallbackCount)
	c.Data(200, "application/json", respBody)
}

// GetVideo handles GET /v1/videos/:id — polls task status.
func (h *VideoHandler) GetVideo(c *gin.Context) {
	taskID := c.Param("id")
	orgID := c.GetInt64("org_id")
	c.Set("skip_call_count", true) // polling read: must not consume the call limit

	task, state, err := h.taskSvc.GetTask(c.Request.Context(), taskID, orgID)
	if err != nil {
		handleVideoError(c, err)
		return
	}

	c.JSON(http.StatusOK, buildStatusResponse(taskID, task, state))
}

// GetVideoContent handles GET /v1/videos/:id/content — proxies video download.
func (h *VideoHandler) GetVideoContent(c *gin.Context) {
	taskID := c.Param("id")
	orgID := c.GetInt64("org_id")
	c.Set("skip_call_count", true) // content read: must not consume the call limit

	upstreamURL, err := h.taskSvc.GetContentURL(c.Request.Context(), taskID, orgID)
	if err != nil {
		handleVideoError(c, err)
		return
	}

	// Stream download with 10-minute timeout
	dlCtx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Minute)
	defer cancel()

	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, upstreamURL, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": "failed to create download request", "type": "server_error"}})
		return
	}

	resp, err := videoDownloadClient.Do(req)
	if err != nil {
		if dlCtx.Err() == context.DeadlineExceeded {
			c.JSON(http.StatusGatewayTimeout, gin.H{"error": gin.H{"message": "download timeout", "type": "server_error", "code": "download_timeout"}})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": "upstream download failed", "type": "server_error"}})
		return
	}
	defer resp.Body.Close()

	// Check upstream response status — return gateway-format errors for non-200
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, resp.Body) // drain body
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
			c.JSON(http.StatusGone, gin.H{"error": gin.H{"message": "video download link expired", "type": "invalid_request_error", "code": "video_expired"}})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": "upstream download error", "type": "server_error", "code": "provider_error"}})
		return
	}

	// Size check (500MB cap)
	if resp.ContentLength > maxVideoDownloadBytes {
		io.Copy(io.Discard, resp.Body) // drain body
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": gin.H{"message": "video file too large (max 500MB)", "type": "invalid_request_error", "code": "payload_too_large"}})
		return
	}

	// Stream response
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "video/mp4"
	}
	c.Header("Content-Type", contentType)
	if resp.ContentLength > 0 {
		c.Header("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	c.Status(http.StatusOK)
	if resp.ContentLength >= 0 {
		io.Copy(c.Writer, resp.Body)
		return
	}
	// Unknown length (chunked, ContentLength == -1): the upfront check above
	// is bypassable, so enforce the cap while streaming. The 200 is already
	// sent — past-cap transfers are truncated and logged, not errorable.
	copied, _ := io.Copy(c.Writer, io.LimitReader(resp.Body, maxVideoDownloadBytes+1))
	if copied > maxVideoDownloadBytes {
		slog.Warn("video download exceeded 500MB cap (unknown length), truncated",
			"task_id", taskID)
	}
}

// maxVideoDownloadBytes caps video file downloads (500MB).
const maxVideoDownloadBytes = 500 * 1024 * 1024

// handleVideoError maps service errors to HTTP responses.
func handleVideoError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, service.ErrTaskNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"message": "video task not found", "type": "invalid_request_error", "code": "video_not_found"}})
	case errors.Is(err, service.ErrTaskNotReady):
		c.JSON(http.StatusConflict, gin.H{"error": gin.H{"message": "video not ready", "type": "invalid_request_error", "code": "video_not_ready"}})
	case errors.Is(err, service.ErrTaskExpired):
		c.JSON(http.StatusGone, gin.H{"error": gin.H{"message": "video download link expired", "type": "invalid_request_error", "code": "video_expired"}})
	case errors.Is(err, service.ErrEncryptionNotConfigured):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"message": err.Error(), "type": "server_error", "code": "encryption_not_configured"}})
	default:
		slog.Error("video task error", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": "internal error", "type": "server_error"}})
	}
}

// buildVideoResponse constructs the initial OpenAI-format response for a created task.
func buildVideoResponse(gwTaskID string, task *domain.VideoTask, req domain.VideoCreateRequest) domain.VideoResponse {
	resp := domain.VideoResponse{
		ID:        gwTaskID,
		Object:    "video",
		Status:    mapInternalStatus(task.Status),
		Model:     task.Model,
		CreatedAt: time.Now().Unix(),
	}
	if req.Seconds > 0 {
		resp.Seconds = strconv.Itoa(req.Seconds)
	}
	if req.Size != "" {
		resp.Size = req.Size
	}
	return resp
}

// buildStatusResponse constructs a status query response.
func buildStatusResponse(gwTaskID string, task *domain.VideoTask, state *service.VideoTaskState) domain.VideoResponse {
	resp := domain.VideoResponse{
		ID:        gwTaskID,
		Object:    "video",
		Status:    mapInternalStatus(task.Status),
		Model:     state.Model,
		CreatedAt: state.CreatedAt,
	}
	if task.Status == "completed" {
		now := time.Now().Unix()
		resp.CompletedAt = &now
		resp.Output = []domain.VideoOutput{
			{Type: "url", URL: "/v1/videos/" + gwTaskID + "/content"},
		}
	}
	if task.Status == "failed" && task.Error != "" {
		resp.Error = &domain.VideoError{Message: task.Error, Code: "generation_failed"}
	}
	return resp
}

// mapInternalStatus converts internal status to OpenAI status.
func mapInternalStatus(status string) string {
	switch status {
	case "pending":
		return "queued"
	case "processing":
		return "in_progress"
	case "completed", "failed":
		return status
	default:
		return status
	}
}

// sizeToAspectRatio converts size string (e.g. "1280x720") to aspect ratio (e.g. "16:9").
func sizeToAspectRatio(size string) string {
	parts := strings.SplitN(size, "x", 2)
	if len(parts) != 2 {
		return ""
	}
	w, err1 := strconv.Atoi(parts[0])
	h, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || w == 0 || h == 0 {
		return ""
	}
	gcd := gcd(w, h)
	return fmt.Sprintf("%d:%d", w/gcd, h/gcd)
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// Back off to a valid UTF-8 boundary so multi-byte runes are not split.
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
