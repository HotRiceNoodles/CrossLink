package service

import "encoding/json"

// ResponsesBilling is the tier / tool half of a /v1/responses bill: the
// effective service tier and the requested vs EXECUTED tool types (types
// only, never payloads). The gateway handler and the admin playground both
// settle through ResponsesSettlement, so a playground row bills like the
// gateway row for the same request.
type ResponsesBilling struct {
	ServiceTier string   `json:"service_tier,omitempty"`
	Requested   []string `json:"requested,omitempty"`
	Executed    []string `json:"executed,omitempty"`
}

// ResponsesPricing mirrors the mapping's extra_config billing keys: neutral
// defaults — a missing tier multiplier is 1, a missing tool price is free.
type ResponsesPricing struct {
	ServiceTierMultipliers map[string]float64 `json:"service_tier_multipliers"`
	ToolPrices             map[string]float64 `json:"tool_prices"`
}

// ResponsesCost breaks a Responses total into its parts.
type ResponsesCost struct {
	TokenCost float64 `json:"token_cost"`
	TierMult  float64 `json:"tier_mult"`
	ToolCost  float64 `json:"tool_cost"`
	TotalCost float64 `json:"total_cost"`
}

// ParseResponsesPricing reads the billing keys out of a route's extra_config.
// Empty or unparsable config prices neutrally.
func ParseResponsesPricing(raw json.RawMessage) ResponsesPricing {
	var cfg ResponsesPricing
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &cfg)
	}
	return cfg
}

// ResponsesSettlement prices one Responses request:
//
//	total = tokenCost × tierMult + Σ price(executed tool)
//
// tokenCost is the prompt-cache priced token cost (inPrice / outPrice per 1K
// tokens, cache reads / writes adjusted by cache). The second return is the
// signed prompt-cache discount — list-price token cost minus billed token
// cost, tier-scaled, tools excluded. A nil billing is a request with no tier
// and no tools.
func ResponsesSettlement(billing *ResponsesBilling, pricing ResponsesPricing, inTok, outTok, cacheRead, cacheCreation int, inPrice, outPrice float64, cache CachePricing) (ResponsesCost, float64) {
	return ResponsesSettlementWithTTL(billing, pricing, inTok, outTok, cacheRead, cacheCreation, 0, inPrice, outPrice, cache)
}

// ResponsesSettlementWithTTL is ResponsesSettlement with an explicit 1-hour
// cache-write subset (ephemeral_1h_input_tokens from an Anthropic upstream on
// the 3B translated path).
func ResponsesSettlementWithTTL(billing *ResponsesBilling, pricing ResponsesPricing, inTok, outTok, cacheRead, cacheCreation, cacheWrite1h int, inPrice, outPrice float64, cache CachePricing) (ResponsesCost, float64) {
	mult := 1.0
	if billing != nil {
		mult = TierMultiplier(pricing, billing.ServiceTier)
	}
	cc := cache.CostWithTTL(inTok, outTok, cacheRead, cacheCreation, cacheWrite1h, inPrice, outPrice)
	toolCost := 0.0
	if billing != nil {
		for _, tool := range billing.Executed {
			if p, ok := pricing.ToolPrices[tool]; ok && p > 0 {
				toolCost += p
			}
		}
	}
	return ResponsesCost{TokenCost: cc.Cost, TierMult: mult, ToolCost: toolCost, TotalCost: cc.Cost*mult + toolCost}, cc.Discount * mult
}

// TierMultiplier is the mapping's price multiplier for a service tier —
// the one configured for that tier, and 1 for any other: a tier the mapping
// does not price, and no tier at all, are billed at list.
func TierMultiplier(pricing ResponsesPricing, tier string) float64 {
	if tier == "" {
		return 1.0
	}
	if m, ok := pricing.ServiceTierMultipliers[tier]; ok && m > 0 {
		return m
	}
	return 1.0
}

// ResponsesRequestBilling reads the service tier and the requested builtin
// tool types out of a Responses request body. Plain function tools carry no
// per-call price and are skipped. Only meaningful for a body the upstream
// actually received (raw passthrough): a translation drops both.
func ResponsesRequestBilling(rawBody []byte) (tier string, requested []string) {
	if len(rawBody) == 0 {
		return "", nil
	}
	var v struct {
		ServiceTier string `json:"service_tier"`
		Tools       []struct {
			Type string `json:"type"`
		} `json:"tools"`
	}
	if json.Unmarshal(rawBody, &v) != nil {
		return "", nil
	}
	seen := map[string]bool{}
	for _, t := range v.Tools {
		if t.Type != "" && t.Type != "function" && !seen[t.Type] {
			seen[t.Type] = true
			requested = append(requested, t.Type)
		}
	}
	return v.ServiceTier, requested
}

// ResponsesExecutedTools reads the EXECUTED builtin tool types out of a
// completed Responses object — the non-stream result body (output items at
// the top level) or the response.completed SSE event (nested under
// "response"). Builtin tool executions surface as typed output items
// (web_search_call, file_search_call, computer_call, ...); message and
// reasoning items are not tools, and a custom function call (function_call)
// carries no per-call price — the same rule the request side applies to the
// "function" tool type. Types only, deduplicated, in order.
func ResponsesExecutedTools(payload []byte) []string {
	if len(payload) == 0 {
		return nil
	}
	var v struct {
		Output []struct {
			Type string `json:"type"`
		} `json:"output"`
		Response struct {
			Output []struct {
				Type string `json:"type"`
			} `json:"output"`
		} `json:"response"`
	}
	if json.Unmarshal(payload, &v) != nil {
		return nil
	}
	items := v.Output
	if len(items) == 0 {
		items = v.Response.Output // completed-event nesting
	}
	seen := map[string]bool{}
	var executed []string
	for _, o := range items {
		if o.Type == "" || o.Type == "message" || o.Type == "reasoning" || o.Type == "function_call" || seen[o.Type] {
			continue
		}
		seen[o.Type] = true
		executed = append(executed, o.Type)
	}
	return executed
}
