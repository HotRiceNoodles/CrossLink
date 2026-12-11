package admin

import (
	"net/http"
	"strconv"

	"github.com/crosslink/internal/unknownparams"
	"github.com/gin-gonic/gin"
)

// UnknownParamsHandler serves the census of what clients send that the
// gateway does not model — unmodeled request fields and anthropic-beta tokens
// — and what became of each: seen, forwarded to a same-protocol upstream,
// stripped on a cross-protocol hop, or rejected by the upstream afterwards
// (gateway adaptation plan
// docs/plans/2026-12-09-claude-code-gateway-adaptation.md §8).
//
//	GET /admin/api/gateway/unknown-params?days=7
//
// Same access as the protocol-capability card: read-only diagnostics, no
// RequireAction. Without Redis the census is empty; a Redis outage on the read
// is reported instead of being shown as "nothing carried".
func UnknownParamsHandler(rec *unknownparams.Recorder) gin.HandlerFunc {
	return func(c *gin.Context) {
		days := unknownparams.DefaultDays
		if raw := c.Query("days"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > unknownparams.RetentionDays {
				errorResp(c, http.StatusBadRequest, ErrUnknownParamsDaysRange,
					"days must be an integer between 1 and "+strconv.Itoa(unknownparams.RetentionDays))
				return
			}
			days = n
		}
		summary, err := rec.Summary(c.Request.Context(), days)
		if err != nil {
			errorResp(c, http.StatusServiceUnavailable, ErrUnknownParamsUnavailable,
				"unknown parameter statistics are unavailable")
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": summary})
	}
}
