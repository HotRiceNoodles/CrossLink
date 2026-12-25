package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
)

// responsesUpstream sends one raw-passthrough request and returns the
// upstream's body, status and — when the adapter offers it — response header.
func responsesUpstream(ctx context.Context, rp provider.ResponsesProvider, body []byte, apiKey string) (io.ReadCloser, int, http.Header, error) {
	if hp, ok := rp.(provider.ResponsesHeaderProvider); ok {
		return hp.ResponsesWithHeader(ctx, body, apiKey)
	}
	rc, status, err := rp.Responses(ctx, body, apiKey)
	return rc, status, nil, err
}

// responsesRelaysRefusal reports whether an upstream refusal of a passthrough
// request is the client's to see as it is: a 4xx that rejects the request
// itself, in the upstream's own JSON (provider.RequestRejection — the same
// verdict the fallback engine acts on elsewhere). Relaying the status is the
// design of the raw route, so such an answer reaches the client with the
// upstream's wording and is filed as the rejection it is. Everything else is
// a failure of the route and goes through the fallback engine — which is
// where a 5xx, a dead credential, an unknown model or a rate limit used to be
// booked as a 200 success.
func responsesRelaysRefusal(status int, body []byte) bool {
	if !json.Valid(body) {
		return false // a proxy's block page is not the upstream rejecting this request
	}
	return provider.RequestRejection(provider.ErrorFromResponse(status, body, nil))
}

// relayResponsesRefusal hands the client the upstream's own 4xx — status and
// body as received — and files it as the rejection it is: the real status,
// the upstream's code / type / param, no tokens, and nothing in the
// idempotency cache (a retry must reach the upstream again; an error used to
// be replayed from the cache for an hour).
func (h *ResponsesHandler) relayResponsesRefusal(c *gin.Context, route *router.RouteResult, req *domain.ResponsesRequest, r *responsesRawResult, start time.Time, fallbackCount, retryCount int) {
	refusal := provider.ErrorFromResponse(r.status, r.raw, nil)
	c.Set("provider", route.Provider.Name())
	if c.Writer.Written() {
		// A 200 stream is already out — a keep-alive went out while an earlier
		// route was waited on: the refusal is told in it, as any failure is.
		writeResponsesStreamFailure(c, refusal)
	} else {
		c.Data(r.status, "application/json", r.raw)
	}
	h.logRejection(c, route, req.Model, r.status, failureErrorType(refusal), errorInfo(refusal), start, fallbackCount, retryCount)
}
