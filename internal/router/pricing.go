package router

import (
	"context"
	"encoding/json"
	"time"

	"github.com/crosslink/internal/pricing"
)

// RoutePricer is the pricing-rule source of the resolver; *service.PricingEngine
// implements it. PriceRoute returns the rule state that applies to one
// mapping at now — nil when nothing applies (the route keeps its list
// prices) — and an error only when the rules could not be read, in which
// case the resolver quotes the list price.
type RoutePricer interface {
	PriceRoute(ctx context.Context, mappingID int64, listIn, listOut float64, now time.Time) (*pricing.RoutePrice, error)
}

// SetRoutePricer installs the pricing-rule source. nil (the default and the
// Community build) leaves every route at its mapping's list prices.
func (r *Resolver) SetRoutePricer(p RoutePricer) {
	r.pricer = p
}

// Reprice re-runs the context tier with the ACTUAL input tokens. At routing
// time the tier was chosen on the request's estimated prompt size; the
// ledger must follow what the upstream bills. The time window and the volume
// tier were decided at routing and stay. In place, so every later reader of
// the route — the budget settle, the usage entry, the response-cache
// snapshot — agrees; call it before the first of those reads.
func (rt *RouteResult) Reprice(inputTokens int) {
	if rt == nil || rt.Pricing == nil {
		return
	}
	in, out, _ := rt.Pricing.Price(inputTokens)
	rt.InputPrice, rt.OutputPrice = in, out
}

// PricingDetail is the ledger record of how the route's prices came out;
// nil when the route is priced at the list price.
func (rt *RouteResult) PricingDetail(inputTokens int) json.RawMessage {
	if rt == nil || rt.Pricing == nil {
		return nil
	}
	b, err := json.Marshal(rt.Pricing.Detail(inputTokens))
	if err != nil {
		return nil
	}
	return b
}
