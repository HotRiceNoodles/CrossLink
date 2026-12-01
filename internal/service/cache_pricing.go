package service

import "encoding/json"

// CachePricing says how upstream prompt-cache tokens are priced relative to
// the mapping's input price. The zero value is "no adjustment": cache-read and
// cache-creation tokens bill at the plain input price. Zero must stay the
// no-op — results built without a route (tests) carry it, and a zero value
// that priced cache tokens for free would be a silent billing hole.
type CachePricing struct {
	// ReadDiscount is the fraction of the input price NOT charged on a
	// cache-read token (0.9 = read tokens bill at 10% of the input price).
	ReadDiscount float64
	// WritePremium is the fraction of the input price ADDED on a cache-creation
	// token (0.25 = write tokens bill at 125%).
	WritePremium float64
}

// AnthropicCachePricing is Anthropic's prompt-cache price list: cache reads at
// 0.1×, 5-minute cache writes at 1.25× the base input price.
var AnthropicCachePricing = CachePricing{ReadDiscount: 0.9, WritePremium: 0.25}

// CacheCost is the outcome of pricing one request under a CachePricing.
type CacheCost struct {
	// Full is the plain token cost: every token at list price.
	Full float64
	// Cost is the cache-adjusted cost actually billed (never negative).
	Cost float64
	// Discount is Full − Cost: positive = the cache saved money, negative =
	// cache writes cost more than the reads saved. Exactly zero under the
	// zero-value pricing.
	Discount float64
}

// Cost prices one request. cacheRead and cacheCreation are subsets of
// inputTokens (the usage pipeline folds both into input_tokens), so the
// adjustment is applied on top of the plain token cost.
func (p CachePricing) Cost(inputTokens, outputTokens, cacheRead, cacheCreation int, inputPrice, outputPrice float64) CacheCost {
	full := inputPrice*float64(inputTokens)/1000 + outputPrice*float64(outputTokens)/1000
	cost := full
	if cacheRead > 0 {
		cost -= inputPrice * float64(cacheRead) * p.ReadDiscount / 1000
	}
	if cacheCreation > 0 {
		cost += inputPrice * float64(cacheCreation) * p.WritePremium / 1000
	}
	if cost < 0 {
		cost = 0
	}
	return CacheCost{Full: full, Cost: cost, Discount: full - cost}
}

// DefaultCachePricing is the route-level default before per-mapping overrides.
// Anthropic-inbound keeps the 0.1×/1.25× list it has always billed; every other
// route bills cache tokens at the plain input price, unchanged — an operator
// opts a mapping into a discount with cache_read_multiplier.
func DefaultCachePricing(routeType string) CachePricing {
	if routeType == "anthropic" {
		return AnthropicCachePricing
	}
	return CachePricing{}
}

// CachePricingOf resolves the effective pricing of one route: the mapping's
// extra_config multipliers (cache_read_multiplier / cache_write_multiplier,
// both relative to the input price) override routeDefault when set. A config
// that fails to parse falls back to the default — never to a guess.
func CachePricingOf(routeDefault CachePricing, extraConfig json.RawMessage) CachePricing {
	var cfg struct {
		CacheReadMultiplier  *float64 `json:"cache_read_multiplier"`
		CacheWriteMultiplier *float64 `json:"cache_write_multiplier"`
	}
	if len(extraConfig) == 0 || json.Unmarshal(extraConfig, &cfg) != nil {
		return routeDefault
	}
	p := routeDefault
	if cfg.CacheReadMultiplier != nil && *cfg.CacheReadMultiplier > 0 {
		p.ReadDiscount = 1 - *cfg.CacheReadMultiplier
	}
	if cfg.CacheWriteMultiplier != nil && *cfg.CacheWriteMultiplier > 0 {
		p.WritePremium = *cfg.CacheWriteMultiplier - 1
	}
	return p
}

// CacheHitMultiplierOf reads extra_config.cache_hit_multiplier: what a
// response-cache HIT costs relative to the mapping's unit prices (0.5 = a HIT
// bills at half the list price). Unset, unparsable or not a positive number
// is 1 — the HIT bills at list price, as it did before the key existed; a
// pricing knob is never guessed.
func CacheHitMultiplierOf(extraConfig json.RawMessage) float64 {
	var cfg struct {
		CacheHitMultiplier *float64 `json:"cache_hit_multiplier"`
	}
	if len(extraConfig) == 0 || json.Unmarshal(extraConfig, &cfg) != nil || cfg.CacheHitMultiplier == nil || *cfg.CacheHitMultiplier <= 0 {
		return 1
	}
	return *cfg.CacheHitMultiplier
}

// CacheHitCost prices one response-cache HIT: the cached token counts at the
// price snapshot the entry carries (the serving prices of the request that
// populated it), times the mapping's HIT multiplier. A multiplier that is not
// positive means 1.
func CacheHitCost(inputTokens, outputTokens int, inputPrice, outputPrice, multiplier float64) CacheCost {
	full := inputPrice*float64(inputTokens)/1000 + outputPrice*float64(outputTokens)/1000
	cost := full
	if multiplier > 0 {
		cost = full * multiplier
	}
	return CacheCost{Full: full, Cost: cost, Discount: full - cost}
}
