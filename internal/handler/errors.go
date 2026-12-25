package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"

	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/internal/translator"
)

// resolveErrorStatus maps a Resolver error to an HTTP status. Alias-on-Community
// is 403; "model exists but every route was filtered out" (ErrNoActiveProvider —
// all circuits open / tier-gated) is a temporary server condition and maps to
// 503 so clients retry instead of treating the model as unknown; a request the
// routing rules pinned to a compute zone with no servable channel there is a
// policy refusal (403 — the gateway kept the request inside its zone rather
// than sending it out, design §3.3); everything else (unknown model, DB query
// failure) stays 404 (the historical behavior).
func resolveErrorStatus(err error) int {
	switch {
	case errors.Is(err, router.ErrProRequired), errors.Is(err, router.ErrZoneUnavailable):
		return http.StatusForbidden
	case errors.Is(err, router.ErrNoActiveProvider), errors.Is(err, router.ErrResolveDegraded):
		return http.StatusServiceUnavailable
	default:
		return http.StatusNotFound
	}
}

// resolveErrorMessage returns a client-safe body message for a Resolve
// failure. The 503 no-active-provider case states the real condition without
// upstream cause detail (which may embed provider internals); the detailed
// cause stays in server logs and usage_logs via logRequestStageError. The
// zone-refusal message names neither the providers filtered out nor the rule
// that pinned the zone — routing internals stay server-side. A key problem
// is named as such: "retry later" would send the client round in circles
// until the operator restores the key.
func resolveErrorMessage(err error) string {
	// An unknown model is a fact about the request. The resolver's own wording
	// ("no provider found for model: x") stayed in the logs, and the client
	// was told "upstream provider error" — a server failure to retry.
	var notFound *router.ModelNotFoundError
	if errors.As(err, &notFound) {
		return fmt.Sprintf("The model `%s` does not exist or you do not have access to it.", notFound.Model)
	}
	if errors.Is(err, router.ErrSecretUnopenable) {
		return "model temporarily unavailable: the stored credentials of its providers cannot be opened on this gateway; contact the operator"
	}
	if errors.Is(err, router.ErrNoActiveProvider) {
		return "model temporarily unavailable: all provider routes are circuit-open or disabled; retry later"
	}
	if errors.Is(err, router.ErrResolveDegraded) {
		return "model routing temporarily unavailable (directory degraded); retry later"
	}
	if errors.Is(err, router.ErrZoneUnavailable) {
		return "this request is restricted to a compute zone and no channel there can serve it right now; it was not sent outside the zone"
	}
	return safeProviderError(err)
}

// errMissingModel is a request that named no model at all — the one field
// every request needs. Answered as a request mistake, not as a model that
// cannot be found, and never as a gateway failure.
var errMissingModel = errors.New("you must provide a model parameter")

// openAIMissingModelBody is that answer in the OpenAI error shape.
func openAIMissingModelBody() gin.H {
	return gin.H{"error": gin.H{"message": errMissingModel.Error(), "type": "invalid_request_error", "param": nil, "code": nil}}
}

// anthropicMissingModelMessage is that answer in Anthropic's wording.
const anthropicMissingModelMessage = "model: field required"

// resolveErrorBody is the error envelope the OpenAI-route handlers answer a
// Resolve failure with: the shape of OpenAI's own errors — a type, and the
// code that says the model is the problem. It used to be a message alone,
// reading "upstream provider error" under a 404.
func resolveErrorBody(err error) gin.H {
	e := gin.H{"message": resolveErrorMessage(err), "type": "server_error", "param": nil, "code": nil}
	switch {
	case errors.Is(err, router.ErrModelNotFound):
		e["type"], e["code"] = "invalid_request_error", "model_not_found"
	case resolveErrorStatus(err) != http.StatusServiceUnavailable:
		// A policy refusal (403): not retried.
		e["type"] = "invalid_request_error"
	}
	return gin.H{"error": e}
}

// mapProviderErrorStatus maps a provider error to an appropriate HTTP status code.
// A pay-as-you-go overflow the budget refused is the gate's own verdict (429,
// or 503 when enforcement itself was down), not an upstream response.
func mapProviderErrorStatus(err error) int {
	var ob *service.OverflowBlockedError
	if errors.As(err, &ob) {
		return ob.HTTPStatus()
	}
	var pe *provider.ProviderError
	if errors.As(err, &pe) {
		switch pe.StatusCode {
		case http.StatusTooManyRequests, http.StatusBadRequest, http.StatusUnprocessableEntity:
			// 400/422 pass through: the upstream's rejection of the request is
			// a client error, not a gateway failure.
			return pe.StatusCode
		}
		// So is any other verdict on the request itself — 413, 415, or a 404
		// for a resource the request named. It used to be answered 502, as if
		// the gateway had failed.
		if provider.RequestRejection(err) {
			return pe.StatusCode
		}
	}
	// A chain in which no route answered in time timed out; it did not fail.
	if provider.AttemptTimeout(err) {
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

// providerRateLimited reports whether err is an upstream 429.
func providerRateLimited(err error) bool {
	var pe *provider.ProviderError
	return errors.As(err, &pe) && pe.StatusCode == http.StatusTooManyRequests
}

// providerRetryAfterHeader sets the Retry-After response header when err carries
// an upstream hint, so clients can back off correctly on a propagated 429.
func providerRetryAfterHeader(c *gin.Context, err error) {
	var pe *provider.ProviderError
	if errors.As(err, &pe) && pe.RetryAfter > 0 {
		c.Header("Retry-After", fmt.Sprintf("%d", int(pe.RetryAfter.Seconds())))
	}
}

// resolveRetryAfterHeader marks gateway-side temporary rejections (503: all
// routes circuit-open, or the mapping directory is degraded) with Retry-After
// so well-behaved clients throttle instead of instantly re-submitting. During
// a DB outage a fail-fast 503 without a backoff hint turns closed-loop
// clients into a self-sustaining dial storm (ladder cap2: 87k failed upstream
// attempts in 2 minutes).
func resolveRetryAfterHeader(c *gin.Context, err error) {
	if errors.Is(err, router.ErrNoActiveProvider) || errors.Is(err, router.ErrResolveDegraded) {
		c.Header("Retry-After", "1")
	}
}

// safeProviderError returns a client-safe error message.
// It preserves provider error messages (already user-facing) but replaces
// internal errors with a generic message to avoid leaking infrastructure details.
// Provider messages are truncated and stripped of common sensitive patterns
// (account IDs, organization IDs) to avoid leaking credentials.
func safeProviderError(err error) string {
	var ob *service.OverflowBlockedError
	if errors.As(err, &ob) {
		return ob.ClientMessage()
	}
	if errors.Is(err, router.ErrModelNotFound) {
		return resolveErrorMessage(err)
	}
	var pe *provider.ProviderError
	if errors.As(err, &pe) {
		// An upstream 400/422 is the upstream talking to the client: its own
		// wording is returned whole (redaction and the storage cap still
		// apply) so agent clients can match on it — see upstream_rejection.go.
		// Every other verdict on the request itself is too.
		if pe.StatusCode == http.StatusBadRequest || pe.StatusCode == http.StatusUnprocessableEntity || provider.RequestRejection(err) {
			return forClient(pe.UpstreamMessage, storageMessageLimit)
		}
		return sanitizeProviderMessage(pe.Message)
	}
	if provider.AttemptTimeout(err) {
		return "upstream provider timeout"
	}
	return "upstream provider error"
}

// openAIErrorBody is the error envelope of the OpenAI-route handlers. A
// refused pay-as-you-go overflow names its type, so a client can tell the
// pool running dry from an upstream refusal; every other error keeps the
// historical message-only shape.
func openAIErrorBody(err error) gin.H {
	var ob *service.OverflowBlockedError
	if errors.As(err, &ob) {
		return gin.H{"error": gin.H{"type": ob.Type(), "message": ob.ClientMessage()}}
	}
	return gin.H{"error": map[string]string{"message": safeProviderError(err)}}
}

// failureErrorType is the usage row's error_type for a failed upstream chain.
// The upstream's verdict on the request itself is the client's doing, not a
// failure of the provider: typed in the upstream's own vocabulary, as the
// admission middleware types the rejections it writes, so the two can be told
// apart where they are counted. Every verdict row used to say provider_error.
func failureErrorType(err error) string {
	var ob *service.OverflowBlockedError
	if errors.As(err, &ob) {
		return ob.Type()
	}
	if provider.RequestRejection(err) {
		return "invalid_request_error"
	}
	return "provider_error"
}

// logChainFailure reports a dispatch no route served, at the level its cause
// deserves. The upstream's verdict on the request itself is the client's to
// act on — no fault of the gateway's or the provider's, and nothing for an
// operator to be paged for — so it is a warning; everything else is an error.
// A client that closed the connection is nobody's failure at all — not even a
// warning.
func logChainFailure(what string, err error, attrs ...any) {
	if errors.Is(err, context.Canceled) {
		slog.Debug(what + ": the client went away")
		return
	}
	if provider.RequestRejection(err) {
		slog.Warn(what+": the upstream rejected the request", attrs...)
		return
	}
	slog.Error(what, attrs...)
}

// errorDetail is everything the usage log needs to diagnose one failure
// (error observability L1.5).
type errorDetail struct {
	Message        string // sanitized, storage-width (1000 runes)
	UpstreamStatus int    // 0 = gateway-side rejection, stored as NULL
	Code           string // upstream error.code
	Type           string // upstream error.type (e.g. invalid_request_error)
	Param          string // upstream error.param — the rejected request field
	Stage          string // request | resolve | translate | upstream | budget | internal
}

// errorInfo classifies a gateway error for the usage log. Stage says WHERE the
// request died; the upstream fields say what the provider said when it did.
func errorInfo(err error) errorDetail {
	var ob *service.OverflowBlockedError
	if errors.As(err, &ob) {
		// The gateway's own verdict, after the pool's accounts had their turn:
		// no upstream status, and the type says whether it was a budget
		// decision or an enforcement outage.
		return errorDetail{Message: ob.ClientMessage(), Type: ob.Type(), Stage: "budget"}
	}
	var pe *provider.ProviderError
	if errors.As(err, &pe) {
		// An error the upstream sent inside a 200 is recorded with the status it
		// really came with; the message says that is what happened.
		return errorDetail{
			Message:        sanitizeMessageForLog(pe.Message),
			UpstreamStatus: pe.WireStatus(),
			Code:           pe.Code,
			Type:           pe.Type,
			Param:          pe.Param,
			Stage:          "upstream",
		}
	}
	stage := "internal"
	switch {
	case errors.Is(err, translator.ErrMissingModel),
		errors.Is(err, translator.ErrMissingMessages),
		errors.Is(err, translator.ErrMissingMaxTokens):
		stage = "translate"
	case errors.Is(err, router.ErrProRequired):
		stage = "resolve"
	}
	return errorDetail{Message: sanitizeMessageForLog(err.Error()), Stage: stage}
}

// attemptRecord is the persisted shape of one fallback attempt. The error
// message is deliberately not included — only the FinalError's message is
// stored (L1 error_message) to avoid duplicating text per row.
type attemptRecord struct {
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	ErrorType      string `json:"error_type,omitempty"`
	UpstreamStatus int    `json:"upstream_status,omitempty"`
	LatencyMs      int64  `json:"latency_ms"`
	Success        bool   `json:"success"`
	Persistent     bool   `json:"persistent,omitempty"`
	// Skipped: the candidate was not called (circuit open, cooling down,
	// locally out of quota, switch budget spent); SkippedReason says which.
	Skipped       bool   `json:"skipped,omitempty"`
	SkippedReason string `json:"skipped_reason,omitempty"`
	// Plan-pool attribution: which account of the provider was involved and,
	// on a failure, the quota class the upstream reported for it.
	AccountID   int64  `json:"account_id,omitempty"`
	AccountName string `json:"account_name,omitempty"`
	QuotaClass  string `json:"quota_class,omitempty"`
	// ParamStrips: M0 version-rule strips performed during this attempt —
	// the durable audit trail (provider + api_version + param + reason).
	ParamStrips []upstream.ParamStrip `json:"param_strips,omitempty"`
}

// attemptsJSON serializes the fallback timeline for the usage log (error
// observability L2). Clean single-attempt successes return nil so the column
// stays NULL and row size stays flat for the common case.
func attemptsJSON(attempts []service.FallbackAttempt) datatypes.JSON {
	// Clean single-attempt successes return nil so the column stays NULL and
	// row size stays flat for the common case — EXCEPT when the attempt
	// performed param strips: a strip on an otherwise clean request is exactly
	// the audit record the M0 plan requires to survive.
	if len(attempts) == 0 ||
		(len(attempts) == 1 && attempts[0].Success && len(attempts[0].ParamStrips) == 0) {
		return nil
	}
	records := make([]attemptRecord, 0, len(attempts))
	for _, a := range attempts {
		records = append(records, attemptRecord{
			Provider:       a.ProviderName,
			Model:          a.ProviderModel,
			ErrorType:      string(a.ErrorType),
			UpstreamStatus: a.UpstreamStatus,
			LatencyMs:      a.LatencyMs,
			Success:        a.Success,
			Persistent:     a.Persistent,
			Skipped:        a.Skipped,
			SkippedReason:  a.SkippedReason,
			AccountID:      a.AccountID,
			AccountName:    a.AccountName,
			QuotaClass:     a.QuotaClass,
			ParamStrips:    a.ParamStrips,
		})
	}
	b, err := json.Marshal(records)
	if err != nil {
		return nil
	}
	return datatypes.JSON(b)
}

// sanitizeProviderMessage truncates provider error messages and strips what
// must not leave the gateway: addresses, credentials, org-xxx account
// identifiers. Client-facing width: 200.
func sanitizeProviderMessage(msg string) string {
	return forClient(msg, clientMessageLimit)
}

// forClient is a message on its way to a client. Redaction comes before the
// cut: a cut through the middle of a key would leave its first half in view.
func forClient(msg string, limit int) string {
	return sanitizeMessage(redactForClient(msg), limit)
}

// sanitizeMessageForLog is the storage-width variant: the usage-log copy is
// admin-only, so it keeps up to 1000 runes (error observability L1.5 — the
// locator details often sit at the end of long upstream JSON errors).
func sanitizeMessageForLog(msg string) string {
	return sanitizeMessage(msg, storageMessageLimit)
}

const (
	clientMessageLimit  = 200
	storageMessageLimit = 1000
)

// sanitizeMessage truncates at a rune boundary (a plain byte slice would cut
// multi-byte CJK characters in half and leave mojibake) and strips common
// account/org ID patterns (e.g. org-abc123, org_abc123).
func sanitizeMessage(msg string, limit int) string {
	if runes := []rune(msg); len(runes) > limit {
		msg = string(runes[:limit])
	}
	// Strip common account/org ID patterns (e.g. org-abc123, org_abc123)
	msg = regexpOrgID.ReplaceAllString(msg, "[REDACTED]")
	return msg
}

var regexpOrgID = regexp.MustCompile(`(?i)\borg[_-][a-zA-Z0-9]{4,}\b`)

// logRequestStageError records a usage row for rejections that return before
// routing (parse / modality / resolve). These previously left no trace in the
// logs at all — a blind spot when counting 4xx (error observability L1.5).
func logRequestStageError(usageSvc *service.UsageService, c *gin.Context, routeType, model string, statusCode int, errorType, stage, message string) {
	if usageSvc == nil {
		return
	}
	start := time.Now()
	var keyID int64
	var teamID int64
	orgID := c.GetInt64("org_id")
	if key := middleware.GetAPIKeyFromContext(c); key != nil {
		keyID = key.ID
		if key.TeamID != nil {
			teamID = *key.TeamID
		}
	}
	c.Set("usage_logged", true)
	submitAttributedUsage(usageSvc, c, &service.UsageEntry{
		GinRequestID:   c.GetString("request_id"),
		RouteType:      routeType,
		ModelRequested: model,
		APIKeyID:       keyID,
		TeamID:         teamID,
		OrgID:          orgID,
		StatusCode:     statusCode,
		ErrorType:      errorType,
		ErrorMessage:   sanitizeMessageForLog(message),
		ErrorStage:     stage,
		LatencyMs:      time.Since(start).Milliseconds(),
	}, nil)
}
