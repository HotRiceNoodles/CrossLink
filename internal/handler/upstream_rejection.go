package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/unknownparams"
	"github.com/gin-gonic/gin"
)

// Upstream client rejections, passed through to the client (gateway adaptation
// plan docs/plans/2026-12-09-claude-code-gateway-adaptation.md §5).
//
// Agent clients recover from capability rejections by matching on the upstream's
// error wording: Claude Code resends without `context_management` when the 400
// names it, compacts and retries on a too-long prompt, and drops a rejected
// beta value by name. A gateway that wraps the message in its own envelope, or
// that reports the rejection as a 200 + SSE error event, breaks that recovery —
// so the upstream's own message and status are returned, and the few rejections
// Claude Code recognizes only in a fixed form are normalized into it.

// upstreamClientRejection reports an upstream 400 or 422.
func upstreamClientRejection(err error) (*provider.ProviderError, bool) {
	var pe *provider.ProviderError
	if errors.As(err, &pe) && (pe.StatusCode == http.StatusBadRequest || pe.StatusCode == http.StatusUnprocessableEntity) {
		return pe, true
	}
	return nil, false
}

// passThroughShouldRetry forwards the upstream's x-should-retry header.
func passThroughShouldRetry(c *gin.Context, err error) {
	var pe *provider.ProviderError
	if errors.As(err, &pe) && pe.ShouldRetry != nil {
		c.Header("x-should-retry", strconv.FormatBool(*pe.ShouldRetry))
	}
}

// noteUpstreamRejection hands a final upstream client rejection to the
// unknown-param census: the request's forwarded names are counted as rejected
// by that upstream. Called where the rejection is written to the client, so
// the census and the response agree on the outcome. A too-long prompt says
// nothing about the carried names and is left out.
func noteUpstreamRejection(c *gin.Context, err error) {
	pe, ok := upstreamClientRejection(err)
	if !ok || isContextLengthRejection(pe) || pe.UpstreamMessage == "" {
		return
	}
	unknownparams.NoteRejection(c.Request.Context(), pe.UpstreamMessage)
}

// upstreamErrorType returns the Anthropic error object's type for an upstream
// client rejection: the upstream's own error.type when it sent one (the
// Anthropic vocabulary on an anthropic-protocol upstream), else the convention
// for a 4xx.
func upstreamErrorType(pe *provider.ProviderError, contextLength bool) string {
	if contextLength || pe.Type == "" {
		return "invalid_request_error"
	}
	return pe.Type
}

// contextLengthMarkers are the wordings openai-protocol and third-party
// upstreams use for "the prompt does not fit the context window". Matched as
// lowercase substrings of the upstream message, alongside the OpenAI error
// code. Anthropic's own "prompt is too long" is recognized by clients natively
// but is listed too, so the token is added uniformly.
var contextLengthMarkers = []string{
	"context_length_exceeded",
	"context length",
	"context window",
	"context limit",
	"prompt is too long",
	"input is too long",
	"too long for requested model",
	"exceeds the maximum",
	"exceeds the context",
	"token limit",
	"max context",
	"上下文长度",
	"上下文上限",
	"输入过长",
	"超出上下文",
}

// isContextLengthRejection reports whether an upstream client rejection says
// the request does not fit the model's context window.
func isContextLengthRejection(pe *provider.ProviderError) bool {
	if pe.Code == "context_length_exceeded" {
		return true
	}
	msg := strings.ToLower(pe.UpstreamMessage)
	for _, m := range contextLengthMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}

const capabilityRejectedToken = "capability_rejected"

// normalizeUpstreamRejection rewrites an upstream rejection message into the
// form Claude Code recognizes, keeping the upstream's wording for
// transparency. ext is the request's admission envelope: it says which
// unmodeled fields and beta values this request actually carried, so a
// rejection is only attributed to a field that was sent.
//
//   - too long: Claude Code treats `capability_rejected: prompt_too_long` the
//     same as Anthropic's "Prompt is too long" and auto-compacts (v2.1.228+).
//   - `context_management` named: Claude Code resends without the field when
//     the message contains `context_management: Extra inputs are not
//     permitted` (v2.1.304+). Without this a third-party endpoint's own
//     wording would surface as an error on the first request of every
//     conversation.
//   - output_config rejected on a request that carries effort: same treatment
//     with `output_config.effort: Extra inputs are not permitted` (v2.1.310+).
//     output_config is forwarded whatever the upstream's api_version since
//     2026-12-10, so a strict upstream's own wording is what the client sees.
//   - a carried beta value named: Claude Code resends without the value when
//     the message carries `capability_rejected: beta_header:<value>`
//     (v2.1.314+).
func normalizeUpstreamRejection(pe *provider.ProviderError, msg string, ext *domain.ProtocolExtensions) (string, bool) {
	if isContextLengthRejection(pe) {
		return "prompt is too long (" + capabilityRejectedToken + ": prompt_too_long): " + msg, true
	}
	if ext == nil {
		return msg, false
	}
	if _, sent := ext.RawParams["context_management"]; sent && strings.Contains(strings.ToLower(msg), "context_management") {
		return "context_management: Extra inputs are not permitted. Upstream response: " + msg, false
	}
	if rejectsEffort(msg, ext) {
		return "output_config.effort: Extra inputs are not permitted. Upstream response: " + msg, false
	}
	if header := ext.Headers["anthropic-beta"]; header != "" {
		lower := strings.ToLower(msg)
		for _, tok := range admission.ParseBetaTokens(header) {
			if strings.Contains(lower, strings.ToLower(tok)) {
				return msg + " (" + capabilityRejectedToken + ": beta_header:" + tok + ")", false
			}
		}
	}
	return msg, false
}

// rejectsEffort reports whether an upstream rejection of this request's
// output_config is about effort. Claude Code retries a 400 on its own without
// effort (and without its beta value) only when the message names
// output_config.effort alongside "Extra inputs are not permitted"
// (v2.1.310+); a third-party wording never matches, so the gateway lends it
// that form. reasoning_effort is the field effort became on an
// OpenAI-protocol hop. A message that names another subfield (task_budget,
// format) is left alone: Claude Code has no retry for those, and blaming
// effort would only cost it a round trip.
func rejectsEffort(msg string, ext *domain.ProtocolExtensions) bool {
	if ext == nil || !carriesEffort(ext) {
		return false
	}
	m := strings.ToLower(msg)
	namesEffort := strings.Contains(m, "output_config") || strings.Contains(m, "reasoning_effort")
	namesOther := strings.Contains(m, "task_budget") || strings.Contains(m, "format")
	return namesEffort && !namesOther
}

func carriesEffort(ext *domain.ProtocolExtensions) bool {
	var oc struct {
		Effort string `json:"effort"`
	}
	return json.Unmarshal(ext.Params["anthropic.output_config"], &oc) == nil && oc.Effort != ""
}
