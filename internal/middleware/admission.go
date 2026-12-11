package middleware

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/unknownparams"
	"github.com/gin-gonic/gin"
)

// AdmissionEnvelopeKey is the gin context key under which the pre-cache
// admission middleware publishes the admitted ProtocolExtensions envelope.
// Handlers consume it instead of re-deriving from the raw body; the key is
// always SET when the middleware ran (value may be a nil *ProtocolExtensions,
// meaning "admitted, nothing to carry").
const AdmissionEnvelopeKey = "crosslink_admission_envelope"

// Admission is the M3.4 pre-cache admission gate (design §2): it runs the
// parameter/beta-header classification BEFORE the response cache and every
// other replayable early-return, so a cached response can never bypass the
// current rules. Scope: exactly /v1/messages and /v1/chat/completions —
// /v1/responses is already excluded from the cache, and other endpoints
// (videos, audio, …) have their own parameter surfaces that would false-trip
// the OpenAI/Anthropic chat classification.
//
// Fast path: no beta header + POST body from the ReadBodyWithBudget cache;
// the classification is one map unmarshal — no candidate resolution happens
// here (that binding arrives with per-candidate application).
func Admission() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !isChatRequest(c) {
			c.Next()
			return
		}
		path := c.Request.URL.Path

		body := GetBodyBytes(c)
		if body == nil {
			// No cached body (read failure upstream): let the handler's own
			// admission fallback decide — never skip the rules silently.
			c.Next()
			return
		}

		var beta string
		if strings.HasSuffix(path, "/v1/messages") {
			beta = c.GetHeader("anthropic-beta")
		}

		env, err := admission.Admit(sourceForPath(path), body, beta)
		if err != nil {
			// Rejections are client errors with a stable message; the UsageLog
			// middleware (earlier in the chain) records the 400 row, pinned to
			// invalid_request_error + the admission stage so parameter-rule
			// rejections are distinguishable from other 400s in usage logs.
			c.Set("error_type", "invalid_request_error")
			c.Set("error_stage", "admission")
			NoteRefused(c, sourceForPath(path), err)
			writeGatewayError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}

		var envPtr *domain.ProtocolExtensions = env
		c.Set(AdmissionEnvelopeKey, envPtr)
		c.Next()
	}
}

// isChatRequest scopes the admission rules to exactly the two chat endpoints
// (see Admission for why).
func isChatRequest(c *gin.Context) bool {
	path := c.Request.URL.Path
	return c.Request.Method == http.MethodPost && (path == "/v1/messages" || path == "/v1/chat/completions")
}

// isCensusRequest scopes the unknown-param census: the two chat endpoints, and
// /v1/responses — whose handler (enterprise edition) publishes its own
// envelope. Attaching an observation is harmless where nothing is published.
func isCensusRequest(c *gin.Context) bool {
	return isChatRequest(c) || (c.Request.Method == http.MethodPost && c.Request.URL.Path == "/v1/responses")
}

func sourceForPath(path string) string {
	if strings.HasSuffix(path, "/v1/messages") {
		return "anthropic"
	}
	return "openai"
}

// NoteRefused publishes a deny-list rejection for the census: the refused
// name goes where the admission envelope would be, and the request's
// observation says it was refused by the gateway. Both admission sites call
// it — this middleware and the handlers' own fallback. A no-op for any other
// rejection: a malformed registered param is not an unknown one.
func NoteRefused(c *gin.Context, source string, err error) {
	name, raw, ok := admission.Refused(err)
	if !ok {
		return
	}
	ext := &domain.ProtocolExtensions{
		SourceProtocol: source,
		RawParams:      map[string]json.RawMessage{name: raw},
	}
	c.Set(AdmissionEnvelopeKey, ext)
	unknownparams.NoteRefused(c.Request.Context(), name)
}

// UnknownParams counts the unmodeled fields and beta tokens a request
// carries (gateway adaptation plan
// docs/plans/2026-12-09-claude-code-gateway-adaptation.md §8). Mounted BEFORE
// Admission: it opens the request's observation before anything downstream
// runs and reports it once the request is over — after Admission said what it
// refused, the outbound bridge said what it did with the carry (forwarded or
// stripped) and the handler noted any upstream rejection. A cache hit, or a
// request refused before an upstream, counts as seen only. The Redis write
// runs off the request goroutine.
func UnknownParams(rec unknownparams.Collector) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !isCensusRequest(c) {
			c.Next()
			return
		}
		ctx := unknownparams.With(c.Request.Context())
		c.Request = c.Request.WithContext(ctx)
		defer func() { rec.Collect(ctx, requestEnvelope(c)) }()
		c.Next()
	}
}

// requestEnvelope returns the admission envelope the request carried (nil
// when admission carried nothing or its fallback never ran).
func requestEnvelope(c *gin.Context) *domain.ProtocolExtensions {
	if v, ok := c.Get(AdmissionEnvelopeKey); ok {
		ext, _ := v.(*domain.ProtocolExtensions)
		return ext
	}
	return nil
}
