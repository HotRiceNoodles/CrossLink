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
	// WritePremium1h is the premium on a cache write made with the 1-hour TTL
	// (Anthropic usage.cache_creation.ephemeral_1h_input_tokens, priced at 2×
	// the base input price on Anthropic's list). Zero with WritePremium1hSet
	// false means those writes bill like every other write — keeping the
	// zero-value pricing a no-op.
	WritePremium1h float64
	// WritePremium1hSet pins WritePremium1h when an operator explicitly sets
	// cache_write_1h_multiplier=1.0 (0 premium) so CostWithTTL does not fall
	// back to WritePremium.
	WritePremium1hSet bool
}

// AnthropicCachePricing is Anthropic's prompt-cache price list: cache reads at
// 0.1×, 5-minute cache writes at 1.25× and 1-hour cache writes at 2× the base
// input price.
var AnthropicCachePricing = CachePricing{ReadDiscount: 0.9, WritePremium: 0.25, WritePremium1h: 1.0}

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
	return p.CostWithTTL(inputTokens, outputTokens, cacheRead, cacheCreation, 0, inputPrice, outputPrice)
}

// CostWithTTL is Cost for a usage whose cache writes are split by TTL:
// cacheWrite1h is the subset of cacheCreation written with the 1-hour TTL and
// takes WritePremium1h. cacheWrite1h can never add tokens: it is a part of
// cacheCreation, which is itself a part of inputTokens.
func (p CachePricing) CostWithTTL(inputTokens, outputTokens, cacheRead, cacheCreation, cacheWrite1h int, inputPrice, outputPrice float64) CacheCost {
	full := inputPrice*float64(inputTokens)/1000 + outputPrice*float64(outputTokens)/1000
	cost := full
	// cacheRead and cacheCreation are disjoint subsets of inputTokens; clamp
	// malformed upstream counts into [0, inputTokens] so an out-of-range
	// cacheRead can never eat into outputTokens' charge or overlap writes.
	inCap := inputTokens
	if inCap < 0 {
		inCap = 0
	}
	if cacheRead < 0 {
		cacheRead = 0
	}
	if cacheRead > inCap {
		cacheRead = inCap
	}
	if cacheCreation < 0 {
		cacheCreation = 0
	}
	if rem := inCap - cacheRead; cacheCreation > rem {
		cacheCreation = rem
	}
	if cacheWrite1h > cacheCreation {
		cacheWrite1h = cacheCreation
	}
	if cacheWrite1h < 0 {
		cacheWrite1h = 0
	}
	if cacheRead > 0 {
		cost -= inputPrice * float64(cacheRead) * p.ReadDiscount / 1000
	}
	if cacheCreation > 0 {
		cost += inputPrice * float64(cacheCreation-cacheWrite1h) * p.WritePremium / 1000
	}
	if cacheWrite1h > 0 {
		premium1h := p.WritePremium1h
		if premium1h == 0 && !p.WritePremium1hSet {
			premium1h = p.WritePremium
		}
		cost += inputPrice * float64(cacheWrite1h) * premium1h / 1000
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
// extra_config multipliers (cache_read_multiplier / cache_write_multiplier /
// cache_write_1h_multiplier, all relative to the input price) override
// routeDefault when set. A config that fails to parse falls back to the
// default — never to a guess.
func CachePricingOf(routeDefault CachePricing, extraConfig json.RawMessage) CachePricing {
	var cfg struct {
		CacheReadMultiplier    *float64 `json:"cache_read_multiplier"`
		CacheWriteMultiplier   *float64 `json:"cache_write_multiplier"`
		CacheWrite1hMultiplier *float64 `json:"cache_write_1h_multiplier"`
	}
	if len(extraConfig) == 0 || json.Unmarshal(extraConfig, &cfg) != nil {
		return routeDefault
	}
	p := routeDefault
	if cfg.CacheReadMultiplier != nil && *cfg.CacheReadMultiplier > 0 {
		p.ReadDiscount = 1 - *cfg.CacheReadMultiplier
	}
	if cfg.CacheWriteMultiplier != nil && *cfg.CacheWriteMultiplier > 0 {
		// When only the flat write multiplier is configured, it applies to
		// writes of either TTL, dropping any 1-hour premium from routeDefault.
		p.WritePremium = *cfg.CacheWriteMultiplier - 1
		p.WritePremium1h = 0
		p.WritePremium1hSet = false
	}
	if cfg.CacheWrite1hMultiplier != nil && *cfg.CacheWrite1hMultiplier > 0 {
		p.WritePremium1h = *cfg.CacheWrite1hMultiplier - 1
		p.WritePremium1hSet = p.WritePremium1h == 0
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

// HitCost prices one response-cache HIT: the entry's token counts at the
// price snapshot it carries (the serving prices of the request that populated
// it) — the prompt-cache tokens at the pricing that request gave them — times
// the mapping's HIT multiplier. A multiplier that is not positive means 1.
//
// Full is every cached token at the plain price, as it is on any row; Cost is
// what the HIT is charged: the filling request's cache-adjusted cost, scaled.
// An entry from before the snapshot kept the prompt cache (PromptCache nil)
// bills its whole input at the plain price, as HITs always did.
func (e *CacheEntry) HitCost(multiplier float64) CacheCost {
	full := e.InputPrice*float64(e.InputTokens)/1000 + e.OutputPrice*float64(e.OutputTokens)/1000
	var pricing CachePricing
	var read, creation, creation1h int
	if e.PromptCache != nil {
		pricing, read, creation, creation1h = e.PromptCache.Pricing, e.PromptCache.ReadTokens, e.PromptCache.CreationTokens, e.PromptCache.Creation1hTokens
	}
	adjusted := pricing.CostWithTTL(e.InputTokens, e.OutputTokens, read, creation, creation1h, e.InputPrice, e.OutputPrice).Cost
	cost := adjusted
	if multiplier > 0 {
		cost = adjusted * multiplier
	}
	return CacheCost{Full: full, Cost: cost, Discount: full - cost}
}
