package service

import (
	"encoding/json"
	"testing"
)

func TestCachePricingZeroValueIsNoOp(t *testing.T) {
	t.Parallel()
	got := CachePricing{}.Cost(1000, 500, 400, 100, 2.0, 8.0)
	if want := 2.0 + 4.0; got.Cost != want || got.Full != want || got.Discount != 0 {
		t.Fatalf("zero-value pricing must bill list price: %+v (want %v)", got, want)
	}
}

func TestCachePricingAnthropicList(t *testing.T) {
	t.Parallel()
	// read 400 @ 0.1×, write 100 @ 1.25×, both folded into the 1000 input tokens
	got := AnthropicCachePricing.Cost(1000, 500, 400, 100, 2.0, 8.0)
	if got.Full != 6.0 {
		t.Fatalf("full cost: got %v want 6", got.Full)
	}
	// 2*1000/1000 − 2*400*0.9/1000 + 2*100*0.25/1000 + 8*500/1000
	want := 2.0 - 0.72 + 0.05 + 4.0
	if diff := got.Cost - want; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("adjusted cost: got %v want %v", got.Cost, want)
	}
	if diff := got.Discount - (6.0 - want); diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("discount: got %v want %v", got.Discount, 6.0-want)
	}
}

func TestCachePricingWriteOnlyIsNegativeDiscount(t *testing.T) {
	t.Parallel()
	// A request that only writes cache costs MORE than list price: the
	// discount is signed, never clamped to zero.
	got := AnthropicCachePricing.Cost(1000, 0, 0, 1000, 2.0, 0)
	if got.Discount >= 0 {
		t.Fatalf("write-only request must report a negative discount: %+v", got)
	}
	if got.Cost <= got.Full {
		t.Fatalf("write-only request must cost more than list price: %+v", got)
	}
}

func TestCachePricingCostNeverNegative(t *testing.T) {
	t.Parallel()
	// Malformed upstream usage (more cached than prompt tokens) must clamp
	// cacheRead into [0, inputTokens] — never producing a negative charge AND
	// never eating into outputTokens' charge.
	got := AnthropicCachePricing.Cost(100, 0, 200, 0, 2.0, 0)
	// Clamped to 100 read tokens @ 0.1× of 2.0/1K = 0.02 (full 0.2, discount 0.18).
	if diff := got.Cost - 0.02; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("clamped cacheRead cost: got %+v want 0.02", got)
	}
	// With output tokens present, excess cacheRead must not discount output:
	// 100 in @ 0.1× (= 0.02) + 500 out @ 8.0/1K (= 4.0) = 4.02.
	withOut := AnthropicCachePricing.Cost(100, 500, 200, 0, 2.0, 8.0)
	if diff := withOut.Cost - 4.02; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("excess cacheRead must not discount output: got %+v want 4.02", withOut)
	}
	// Disjoint clamp: cacheCreation cannot push cacheRead + cacheCreation past inputTokens.
	overlap := AnthropicCachePricing.Cost(100, 0, 80, 50, 2.0, 0)
	// 80 read @ 0.1× (= 0.016) + 20 write @ 1.25× (= 0.05) = 0.066.
	if diff := overlap.Cost - 0.066; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("overlapping cacheRead+cacheCreation must clamp to inputTokens: got %+v want 0.066", overlap)
	}
	// Extreme discount (> 100%) still clamps final cost at 0.
	extreme := CachePricing{ReadDiscount: 1.5}.Cost(100, 0, 100, 0, 2.0, 0)
	if extreme.Cost != 0 {
		t.Fatalf("extreme discount must clamp at 0: %+v", extreme)
	}
}

func TestDefaultCachePricingPerRoute(t *testing.T) {
	t.Parallel()
	if DefaultCachePricing("anthropic") != AnthropicCachePricing {
		t.Fatal("anthropic route must keep the 0.1x/1.25x list")
	}
	for _, rt := range []string{"openai", "responses", "playground", ""} {
		if DefaultCachePricing(rt) != (CachePricing{}) {
			t.Fatalf("route %q must default to no adjustment", rt)
		}
	}
}

func TestCachePricingOfOverridesAndFallbacks(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		base CachePricing
		want CachePricing
	}{
		{"no config keeps default", "", AnthropicCachePricing, AnthropicCachePricing},
		{"no cache keys keeps default", `{"num_retries":2}`, CachePricing{}, CachePricing{}},
		{"read override", `{"cache_read_multiplier":0.5}`, CachePricing{}, CachePricing{ReadDiscount: 0.5}},
		{"write override", `{"cache_write_multiplier":1.5}`, CachePricing{}, CachePricing{WritePremium: 0.5}},
		{"both overrides replace the anthropic list", `{"cache_read_multiplier":0.5,"cache_write_multiplier":2}`, AnthropicCachePricing, CachePricing{ReadDiscount: 0.5, WritePremium: 1}},
		{"non-positive is ignored", `{"cache_read_multiplier":0,"cache_write_multiplier":-1}`, AnthropicCachePricing, AnthropicCachePricing},
		{"wrong type falls back to default", `{"cache_read_multiplier":"0.5"}`, CachePricing{}, CachePricing{}},
		{"malformed json falls back to default", `{not json`, AnthropicCachePricing, AnthropicCachePricing},
	}
	for _, tc := range cases {
		raw := json.RawMessage(tc.raw)
		if got := CachePricingOf(tc.base, raw); got != tc.want {
			t.Errorf("%s: got %+v want %+v", tc.name, got, tc.want)
		}
	}
}

func TestCacheHitMultiplierOf(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		want float64
	}{
		{"unset is list price", `{"num_retries":2}`, 1},
		{"empty is list price", ``, 1},
		{"configured", `{"cache_hit_multiplier":0.5}`, 0.5},
		{"markup above list is allowed", `{"cache_hit_multiplier":1.2}`, 1.2},
		{"zero is ignored", `{"cache_hit_multiplier":0}`, 1},
		{"negative is ignored", `{"cache_hit_multiplier":-1}`, 1},
		{"wrong type is ignored", `{"cache_hit_multiplier":"0.5"}`, 1},
		{"malformed json is ignored", `{not json`, 1},
	}
	for _, tc := range cases {
		if got := CacheHitMultiplierOf(json.RawMessage(tc.raw)); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

func TestCacheEntry_HitCost(t *testing.T) {
	t.Parallel()
	near := func(a, b float64) bool { d := a - b; return d < 1e-12 && d > -1e-12 }
	// 12 in @ 3 and 6 out @ 12 per 1K = 0.108 at list price.
	hit := func(in, out int, pIn, pOut, multiplier float64) CacheCost {
		return (&CacheEntry{InputTokens: in, OutputTokens: out, InputPrice: pIn, OutputPrice: pOut}).HitCost(multiplier)
	}
	if got := hit(12, 6, 3, 12, 0.5); !near(got.Full, 0.108) || !near(got.Cost, 0.054) || !near(got.Discount, 0.054) {
		t.Fatalf("half-price HIT: %+v", got)
	}
	// Multiplier 1 and a non-positive one both bill list price, discount 0.
	for _, m := range []float64{1, 0, -1} {
		if got := hit(12, 6, 3, 12, m); !near(got.Full, 0.108) || !near(got.Cost, 0.108) || got.Discount != 0 {
			t.Fatalf("multiplier %v: %+v", m, got)
		}
	}
	// A price-less entry (legacy or zero-price model) stays free.
	if got := hit(7, 3, 0, 0, 0.5); got != (CacheCost{}) {
		t.Fatalf("price-less HIT: %+v", got)
	}

	// The prompt-cache tokens of the request that filled the entry are billed
	// as that request billed them: 100 in @ 2 (40 of them reads at a tenth,
	// 10 writes at 1.25, 4 of those at the 1-hour 2×) and 50 out @ 8 per 1K.
	cache := &PromptCache{ReadTokens: 40, CreationTokens: 10, Creation1hTokens: 4,
		Pricing: CachePricing{ReadDiscount: 0.9, WritePremium: 0.25, WritePremium1h: 1}}
	entry := func() *CacheEntry {
		return &CacheEntry{InputTokens: 100, OutputTokens: 50, InputPrice: 2, OutputPrice: 8, PromptCache: cache}
	}
	// plain 50 × 2 + reads 40 × 0.2 + writes 6 × 2.5 + 1h writes 4 × 4 + output 50 × 8 = 539.
	const adjusted, full = 0.539, 0.6
	for _, tc := range []struct {
		name       string
		multiplier float64
		cost       float64
	}{
		{"at the filling request's cost", 1, adjusted},
		{"half of it", 0.5, adjusted / 2},
		{"a non-positive multiplier means 1", 0, adjusted},
	} {
		if got := entry().HitCost(tc.multiplier); !near(got.Full, full) || !near(got.Cost, tc.cost) || !near(got.Discount, full-tc.cost) {
			t.Errorf("%s: %+v", tc.name, got)
		}
	}
	// An entry from before the snapshot kept the prompt cache bills its whole
	// input at the plain price, as HITs always did.
	if got := (&CacheEntry{InputTokens: 100, OutputTokens: 50, InputPrice: 2, OutputPrice: 8}).HitCost(1); !near(got.Cost, full) || got.Discount != 0 {
		t.Fatalf("an entry without a prompt-cache snapshot: %+v", got)
	}
	// Counts past the input are clamped to it, the way CostWithTTL clamps them:
	// 500 reads on 100 input bill 100 at a tenth — 0.6 − 0.18 — and never eat
	// into the output's charge.
	over := &CacheEntry{InputTokens: 100, OutputTokens: 50, InputPrice: 2, OutputPrice: 8,
		PromptCache: &PromptCache{ReadTokens: 500, CreationTokens: 500, Pricing: CachePricing{ReadDiscount: 0.9}}}
	if got := over.HitCost(1); !near(got.Cost, 0.42) {
		t.Fatalf("counts past the input are clamped: %+v", got)
	}
}
