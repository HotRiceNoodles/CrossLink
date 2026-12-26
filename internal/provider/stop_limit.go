package provider

import (
	"context"
	"fmt"

	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/domain"
)

// maxStopSequences is how many stop sequences the OpenAI chat wire takes. A
// Messages request may carry any number of them; translated, they all used to
// go out, and an upstream that enforces its limit refused the whole request
// over the fifth.
const maxStopSequences = 4

// stopLimitStripReason audits a stop sequence left off the wire for the
// upstream's own limit (not for a missing equivalent on its protocol).
const stopLimitStripReason = "upstream_limit"

// capStopSequences is req with its stop list cut to maxStopSequences, and
// what was cut recorded on the attempt's strip sink. The request itself is
// left as it is — it is the caller's, and its fingerprint is taken again
// after the call (idempotency) — so a cut is made on a shallow copy. No-op
// for a list within the limit, a single stop, and a stop that is not a
// translated list (an OpenAI client's own list is its protocol's business).
func capStopSequences(ctx context.Context, req *domain.OpenAIRequest, providerName string) *domain.OpenAIRequest {
	seqs, ok := req.Stop.([]string)
	if !ok || len(seqs) <= maxStopSequences {
		return req
	}
	capped := *req
	capped.Stop = seqs[:maxStopSequences]
	upstream.RecordParamStrip(ctx, upstream.ParamStrip{
		Provider: providerName,
		Param:    fmt.Sprintf("stop_sequences[%d:]", maxStopSequences),
		Reason:   stopLimitStripReason,
	})
	return &capped
}
