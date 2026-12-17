package router

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/pricing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakePricer struct {
	calls atomic.Int32
	err   error
	// build makes the RoutePrice from the list prices it was handed; nil
	// stands for a mapping without rules.
	build func(listIn, listOut float64, now time.Time) *pricing.RoutePrice
}

func (f *fakePricer) PriceRoute(_ context.Context, _ int64, listIn, listOut float64, now time.Time) (*pricing.RoutePrice, error) {
	f.calls.Add(1)
	if f.err != nil {
		return nil, f.err
	}
	if f.build == nil {
		return nil, nil
	}
	return f.build(listIn, listOut, now), nil
}

func fp(v float64) *float64 { return &v }

// pricingTestResolver is a resolver over one mapping (id 42, list prices
// 3 / 15) with the given pricer.
func pricingTestResolver(t *testing.T, p RoutePricer) *Resolver {
	t.Helper()
	m := poolMapping(42, "m", "up-m", 10, planProvider(1, "priced", "{}"), "{}")
	m.InputPrice, m.OutputPrice = 3, 15
	repo := &wildcardRepoFake{}
	repo.data = map[string][]model.ProviderModel{"m": {m}}
	r := newWildcardResolver(t, repo, "priced")
	r.SetRoutePricer(p)
	return r
}

var (
	pricingShortTier = pricing.Rule{ID: 1, Kind: pricing.KindContextTier, Min: 0, Max: 1000, MultIn: fp(0.5), MultOut: fp(0.5)}
	pricingLongTier  = pricing.Rule{ID: 2, Kind: pricing.KindContextTier, Min: 1000, Max: -1, AbsIn: fp(6), AbsOut: fp(30)}
	pricingAllDay    = pricing.Rule{ID: 3, Kind: pricing.KindTimeWindow, TZ: "UTC", MultOut: fp(2)}
)

func TestResolver_NoPricerKeepsListPrices(t *testing.T) {
	r := pricingTestResolver(t, nil)
	routes, err := r.Resolve(context.Background(), "m", 0)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	assert.Equal(t, 3.0, routes[0].InputPrice)
	assert.Equal(t, 15.0, routes[0].OutputPrice)
	assert.Equal(t, int64(42), routes[0].ModelID, "the mapping id rides the route for the pricer")
	assert.Nil(t, routes[0].Pricing)

	// Nothing to re-run: the route keeps its prices and has no ledger record.
	routes[0].Reprice(5000)
	assert.Equal(t, 3.0, routes[0].InputPrice)
	assert.Nil(t, routes[0].PricingDetail(5000))
}

func TestResolver_PricesRoutesPerRequest(t *testing.T) {
	p := &fakePricer{build: func(in, out float64, now time.Time) *pricing.RoutePrice {
		return pricing.NewRoutePrice(in, out, []pricing.Rule{pricingShortTier, pricingLongTier, pricingAllDay}, now, 0)
	}}
	r := pricingTestResolver(t, p)

	// Unknown prompt: no context tier; the window doubles the output price.
	routes, err := r.Resolve(context.Background(), "m", 0)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	assert.Equal(t, 3.0, routes[0].InputPrice)
	assert.Equal(t, 30.0, routes[0].OutputPrice)
	require.NotNil(t, routes[0].Pricing)

	// Estimated short prompt: the tier halves both prices, the window doubles
	// the output on top.
	routes, err = r.Resolve(pricing.WithInputEstimate(context.Background(), 500), "m", 0)
	require.NoError(t, err)
	assert.Equal(t, 1.5, routes[0].InputPrice)
	assert.Equal(t, 15.0, routes[0].OutputPrice)

	// The upstream reports a long prompt: the settlement re-runs the tier in
	// place, so every later reader of the route quotes the tier price.
	routes[0].Reprice(1500)
	assert.Equal(t, 6.0, routes[0].InputPrice)
	assert.Equal(t, 60.0, routes[0].OutputPrice)
	var detail pricing.Detail
	require.NoError(t, json.Unmarshal(routes[0].PricingDetail(1500), &detail))
	assert.Equal(t, 3.0, detail.ListInputPrice)
	assert.Equal(t, 15.0, detail.ListOutputPrice)
	assert.Equal(t, 6.0, detail.InputPrice)
	require.Len(t, detail.Hits, 2)
	assert.Equal(t, int64(2), detail.Hits[0].RuleID)
	assert.Equal(t, pricing.KindContextTier, detail.Hits[0].Kind)
	assert.Equal(t, 1500, detail.Hits[0].InputTokens)
	assert.Equal(t, int64(3), detail.Hits[1].RuleID)
	assert.Equal(t, pricing.KindTimeWindow, detail.Hits[1].Kind)

	// Pricing is per request, resolver cache hits included.
	assert.EqualValues(t, 2, p.calls.Load())
}

func TestResolver_PricerFailureQuotesListPrice(t *testing.T) {
	r := pricingTestResolver(t, &fakePricer{err: errors.New("db down")})
	routes, err := r.Resolve(context.Background(), "m", 0)
	require.NoError(t, err, "a pricing failure must not fail the request")
	require.Len(t, routes, 1)
	assert.Equal(t, 3.0, routes[0].InputPrice)
	assert.Equal(t, 15.0, routes[0].OutputPrice)
	assert.Nil(t, routes[0].Pricing)

	r = pricingTestResolver(t, &fakePricer{})
	routes, err = r.Resolve(context.Background(), "m", 0)
	require.NoError(t, err)
	assert.Equal(t, 3.0, routes[0].InputPrice, "a mapping without rules")
	assert.Nil(t, routes[0].Pricing)
}

func TestInputEstimateContext(t *testing.T) {
	assert.Equal(t, 0, pricing.InputEstimate(context.Background()), "unknown")
	assert.Equal(t, 0, pricing.InputEstimate(pricing.WithInputEstimate(context.Background(), 0)), "a zero estimate is not an estimate")
	assert.Equal(t, 120, pricing.InputEstimate(pricing.WithInputEstimate(context.Background(), 120)))
}
