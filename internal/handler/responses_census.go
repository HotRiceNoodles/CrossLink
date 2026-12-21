package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/unknownparams"
	"github.com/gin-gonic/gin"
)

// Census of what /v1/responses carries that the gateway does not model
// (gateway adaptation plan
// docs/plans/2026-12-09-claude-code-gateway-adaptation.md §20).
//
// This endpoint has no admission gate. A passthrough route (3A) forwards the
// original body as it is, so an unmodeled field reaches that upstream; a
// translation (3B) rebuilds the body from the request struct and drops it.
// The census records which it was, per field, the same way it does for the
// two chat endpoints; a translation also leaves the per-attempt audit record.

// publishResponsesCarry lists the request's unmodeled top-level fields and
// publishes them where the census middleware looks (AdmissionEnvelopeKey).
func publishResponsesCarry(c *gin.Context, rawBody []byte) {
	c.Set(middleware.AdmissionEnvelopeKey, admission.AdmitResponses(rawBody))
}

// noteResponsesOutcomes tells the census what this route does with the carry:
// a passthrough forwards it, a translation strips it. The last call wins, as
// on the chat endpoints. A no-op when the request carries nothing unmodeled.
func noteResponsesOutcomes(ctx context.Context, carry *domain.ProtocolExtensions, route *router.RouteResult) {
	if carry == nil {
		return
	}
	unknownparams.NoteOutcomes(ctx, carry, routeSupportsResponses(route), route.Provider.Name(), route.ProviderModel)
}

// auditResponsesCarry records, on the attempt's strip sink, each unmodeled
// field the translation drops — the record a cross-protocol hop leaves for
// the chat endpoints.
func auditResponsesCarry(ctx context.Context, carry *domain.ProtocolExtensions, providerName string) {
	if carry == nil {
		return
	}
	names := make([]string, 0, len(carry.RawParams))
	for name := range carry.RawParams {
		names = append(names, name)
	}
	sort.Strings(names) // map order is random; the audit must be stable
	for _, name := range names {
		upstream.RecordParamStrip(ctx, upstream.ParamStrip{
			Provider: providerName,
			Param:    name,
			Reason:   provider.CrossProtocolStripReason,
		})
	}
}

// noteResponsesRejection hands the census an upstream client rejection that
// came back as an error (a translation). Any other failure is ignored: a
// timeout or a 5xx says nothing about the carried fields.
func noteResponsesRejection(c *gin.Context, err error) {
	var pe *provider.ProviderError
	if errors.As(err, &pe) && (pe.StatusCode == http.StatusBadRequest || pe.StatusCode == http.StatusUnprocessableEntity) {
		unknownparams.NoteRejection(c.Request.Context(), pe.UpstreamMessage)
	}
}

// noteResponsesRawRejection hands the census an upstream client rejection
// that came back as a raw passthrough response.
func noteResponsesRawRejection(c *gin.Context, status int, body []byte) {
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		return
	}
	unknownparams.NoteRejection(c.Request.Context(), upstreamMessageOf(body))
}

// responsesErrorBodyCap bounds how much of a refused passthrough response is
// read for its message: error bodies are small JSON envelopes.
const responsesErrorBodyCap = 8 << 10

// readRefusedResponsesBody drains a refused passthrough response, bounded.
func readRefusedResponsesBody(rc io.Reader) []byte {
	body, _ := io.ReadAll(io.LimitReader(rc, responsesErrorBodyCap))
	return body
}

// upstreamMessageOf pulls the message out of an upstream error body in
// either envelope — {"error":{"message":…}} or a bare {"message":…} /
// {"error":"…} — and falls back to the trimmed body.
func upstreamMessageOf(body []byte) string {
	var e struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	var shaped struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(e.Error, &shaped) == nil && shaped.Message != "" {
		return shaped.Message
	}
	var plain string
	if json.Unmarshal(e.Error, &plain) == nil {
		return plain
	}
	return ""
}
