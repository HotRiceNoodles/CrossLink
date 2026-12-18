package router

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
)

// LatencyProvider fetches average latency for a provider.
// Implemented by service.LatencyService.
type LatencyProvider interface {
	GetAvgLatency(ctx context.Context, providerName string) float64
}

type StrategyName string

const (
	StrategyWeightedRandom StrategyName = "weighted_random"
	StrategyRoundRobin     StrategyName = "round_robin"
	StrategyLeastLatency   StrategyName = "least_latency"
	StrategyLeastCost      StrategyName = "least_cost"
	StrategyCanary         StrategyName = "canary"
	StrategyLeastBusy      StrategyName = "least_busy"
	// StrategyPriority is strict primary/backup: the healthy primary with the
	// lowest Priority serves, the rest follow in priority order. Pro.
	StrategyPriority StrategyName = "priority"
	// StrategyBestPath scores every healthy primary on cost, latency, load
	// and health and takes the best. Enterprise.
	StrategyBestPath StrategyName = "best_path"
)

// GateChecker is implemented by license.Gate to check tier access.
// nil GateChecker means all strategies are valid (Community/NoopGate behavior).
type GateChecker interface {
	RequirePro() error
	RequireEnterprise() error
}

// IsValidStrategy checks if a strategy is available for the current license tier.
// Pass nil gate to allow all known strategies (Community/NoopGate behavior).
func IsValidStrategy(name StrategyName, gate GateChecker) bool {
	if gate == nil {
		switch name {
		case StrategyWeightedRandom, StrategyRoundRobin, StrategyLeastLatency,
			StrategyLeastCost, StrategyCanary, StrategyLeastBusy,
			StrategyPriority, StrategyBestPath:
			return true
		}
		return false
	}
	switch name {
	case StrategyWeightedRandom, StrategyRoundRobin:
		return true
	case StrategyLeastLatency, StrategyLeastBusy, StrategyPriority:
		return gate.RequirePro() == nil
	case StrategyLeastCost, StrategyCanary, StrategyBestPath:
		return gate.RequireEnterprise() == nil
	}
	return false
}

type RouteCandidate struct {
	Provider       provider.Provider
	ProviderModel  string
	ProviderRow    *model.Provider
	InputPrice     float64
	OutputPrice    float64
	Weight         int
	Priority       int
	ModelID        int64
	ModelName      string
	AvgLatencyMs   float64
	CanaryPercent  int
	ActiveRequests int64
	RetryConfig    provider.RetryConfig
	FallbackModels []string
	FallbackCfg    FallbackConfig
	ExtraConfig    json.RawMessage
	MaxContext     *int
	// Modality: endpoint family this mapping declares (图片方案 P3, design
	// §5.2). "" = unclassified, kept by every endpoint family (zero-break
	// legacy semantics); explicit values gate below.
	Modality string
	// M3.2/P3 model-level extension controls (see RouteResult).
	RequestOverrides  map[string]any
	AllowedExtensions []string
	// ThinkingDialect is the mapping's thinking_dialect (see RouteResult).
	ThinkingDialect string
	// ForwardTopK is the mapping's forward_top_k (see RouteResult).
	ForwardTopK bool
	// PlanConfig is the provider's plan-pool section, parsed once per resolve
	// (see RouteResult).
	PlanConfig *provider.PlanConfig
	// PrevAPIKey / PrevKeyUntil: the key a rotation replaced and the end of
	// its grace window, resolved with the provider's key (see RouteResult).
	PrevAPIKey   string
	PrevKeyUntil time.Time
}

type RoutingStrategy interface {
	Select(ctx context.Context, candidates []RouteCandidate) (picked *RouteCandidate, ordered []*RouteResult)
	Name() StrategyName
}

func splitPrimariesFallbacks(candidates []RouteCandidate) (primaries, fallbacks []RouteCandidate) {
	for _, c := range candidates {
		if c.Weight > 0 {
			primaries = append(primaries, c)
		} else {
			fallbacks = append(fallbacks, c)
		}
	}
	return
}

func candidateToRouteResult(c RouteCandidate) *RouteResult {
	return &RouteResult{
		Provider:          c.Provider,
		ProviderModel:     c.ProviderModel,
		InputPrice:        c.InputPrice,
		OutputPrice:       c.OutputPrice,
		ProviderRow:       c.ProviderRow,
		RetryConfig:       c.RetryConfig,
		FallbackModels:    c.FallbackModels,
		FallbackConfig:    c.FallbackCfg,
		ExtraConfig:       c.ExtraConfig,
		Weight:            c.Weight,
		Priority:          c.Priority,
		MaxContext:        c.MaxContext,
		Modality:          c.Modality,
		ModelID:           c.ModelID,
		RequestOverrides:  c.RequestOverrides,
		AllowedExtensions: c.AllowedExtensions,
		ThinkingDialect:   c.ThinkingDialect,
		ForwardTopK:       c.ForwardTopK,
		PlanConfig:        c.PlanConfig,
		PrevAPIKey:        c.PrevAPIKey,
		PrevKeyUntil:      c.PrevKeyUntil,
	}
}

// ModelOverrideFields is the allow-table for request_overrides keys (M3.2):
// generation params an admin may inject/override per model mapping. The
// plan's deny-list (model/messages/tools/tool_choice/stream/stream_options/
// max_tokens/max_completion_tokens/auth) is enforced by NOT being here —
// "其他字段也须在允许表内;非法配置不能静默忽略".
var ModelOverrideFields = map[string]string{
	"temperature":     "number",
	"top_p":           "number",
	"enable_thinking": "bool",
}

// DialectExtensionFields is the allow-table for allowed_extensions opt-ins:
// registered admission dialect params a route may forward upstream.
var DialectExtensionFields = map[string]bool{
	"enable_thinking": true,
	// output_config stays in the table for backward compatibility only —
	// existing rows carry it and the write validator must keep accepting
	// them. It gates nothing anymore: output_config forwards by default
	// wherever the upstream can take it (service.routeForwardsOutputConfig,
	// 2026-12-06), and the admin UI no longer offers it.
	"output_config": true,
	// OpenAI's cache-routing hint (plan-pool KV-cache affinity,
	// docs/design/coding-token-plan-pool.md §7.1): forwarded to
	// openai-protocol upstreams on opted-in routes only.
	"prompt_cache_key": true,
}

// ValidateModelExtensionConfig validates the request_overrides,
// allowed_extensions, Responses billing, prompt-cache pricing and in-route
// retry keys of a model mapping's extra_config BEFORE the row is persisted
// (M3.2 "配置写入和实际执行双重校验" — write half). Values are shape-checked
// against the allow-table types; the execution half re-checks at dispatch.
func ValidateModelExtensionConfig(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var cfg struct {
		RequestOverrides       map[string]any     `json:"request_overrides"`
		AllowedExtensions      []string           `json:"allowed_extensions"`
		ServiceTierMultipliers map[string]float64 `json:"service_tier_multipliers"`
		ToolPrices             map[string]float64 `json:"tool_prices"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil // malformed extra_config as a whole is not this validator's lane
	}
	for k, v := range cfg.RequestOverrides {
		wantType, ok := ModelOverrideFields[k]
		if !ok {
			return fmt.Errorf("request_overrides: %q is not an overridable generation param (allowed: temperature, top_p, enable_thinking)", k)
		}
		if !matchesOverrideShape(v, wantType) {
			return fmt.Errorf("request_overrides: %q must be a %s", k, wantType)
		}
	}
	for _, k := range cfg.AllowedExtensions {
		if !DialectExtensionFields[k] {
			allowed := make([]string, 0, len(DialectExtensionFields))
			for name := range DialectExtensionFields {
				allowed = append(allowed, name)
			}
			sort.Strings(allowed)
			return fmt.Errorf("allowed_extensions: %q is not a registered dialect param (allowed: %s)", k, strings.Join(allowed, ", "))
		}
	}
	// Responses billing (方案 L2 write half): multipliers and tool prices are
	// neutral by default; when configured they must be positive so a typo
	// cannot silently zero-out (or explode) settlement.
	for tier, mult := range cfg.ServiceTierMultipliers {
		if mult <= 0 {
			return fmt.Errorf("service_tier_multipliers: %q must be > 0 (got %v)", tier, mult)
		}
	}
	for tool, price := range cfg.ToolPrices {
		if price < 0 {
			return fmt.Errorf("tool_prices: %q must be >= 0 (got %v)", tool, price)
		}
	}
	if err := validateCachePricing(raw); err != nil {
		return err
	}
	if err := validateFallbackModels(raw); err != nil {
		return err
	}
	if err := validateThinkingDialect(raw); err != nil {
		return err
	}
	if err := validateForwardTopK(raw); err != nil {
		return err
	}
	return validateRetryConfig(raw)
}

// validateForwardTopK checks a mapping's forward_top_k (read by
// parseExtraConfig): absent or null leaves it off; anything else must be a
// boolean. Decoded as `any` for the same reason as validateRetryConfig.
func validateForwardTopK(raw json.RawMessage) error {
	var cfg struct {
		ForwardTopK any `json:"forward_top_k"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil // unreachable with `any` fields; same lane rule as the caller
	}
	switch v := cfg.ForwardTopK.(type) {
	case nil, bool:
	default:
		return fmt.Errorf("forward_top_k: must be a boolean (got %T)", v)
	}
	return nil
}

// validateThinkingDialect checks a mapping's thinking_dialect (read by
// parseExtraConfig): absent, null or "" declares none; anything else must be
// one of admission.ThinkingDialects. Decoded as `any` on purpose — the reason
// is validateRetryConfig's: a typo must be refused, not silently ignored.
func validateThinkingDialect(raw json.RawMessage) error {
	var cfg struct {
		ThinkingDialect any `json:"thinking_dialect"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil // unreachable with `any` fields; same lane rule as the caller
	}
	switch v := cfg.ThinkingDialect.(type) {
	case nil:
	case string:
		if v != "" && !admission.ThinkingDialects[v] {
			allowed := make([]string, 0, len(admission.ThinkingDialects))
			for name := range admission.ThinkingDialects {
				allowed = append(allowed, name)
			}
			sort.Strings(allowed)
			return fmt.Errorf("thinking_dialect: %q is not a known thinking switch form (allowed: %s)", v, strings.Join(allowed, ", "))
		}
	default:
		return fmt.Errorf("thinking_dialect: must be a string (got %T)", v)
	}
	return nil
}

// validateFallbackModels checks the cross-model fallback chain of a mapping's
// extra_config (read by FallbackEngine.ExpandFallbackRoutes as a plain list of
// names): a list of non-blank, distinct model names. A mis-shaped value is
// refused rather than skipped — a chain that silently never fires is a
// resilience hole. Decoded as `any` for the same reason as validateRetryConfig.
func validateFallbackModels(raw json.RawMessage) error {
	var cfg struct {
		FallbackModels any `json:"fallback_models"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil // unreachable with `any` fields; same lane rule as the caller
	}
	switch v := cfg.FallbackModels.(type) {
	case nil:
		return nil
	case []any:
		seen := make(map[string]struct{}, len(v))
		for _, item := range v {
			name, ok := item.(string)
			if !ok || strings.TrimSpace(name) == "" {
				return fmt.Errorf("fallback_models: every entry must be a non-blank model name (got %v)", item)
			}
			if _, dup := seen[name]; dup {
				return fmt.Errorf("fallback_models: duplicate entry %q", name)
			}
			seen[name] = struct{}{}
		}
		return nil
	default:
		return fmt.Errorf("fallback_models: must be a list of model names (got %T)", cfg.FallbackModels)
	}
}

// ValidateFallbackSelfReference refuses a mapping whose fallback chain names
// its own model_name: the chain is resolved by name, so that entry leads back
// to this mapping (and its siblings) and never leaves the model. modelName is
// the mapping's own virtual name; the shape of the chain is checked separately
// by ValidateModelExtensionConfig.
func ValidateFallbackSelfReference(raw json.RawMessage, modelName string) error {
	if modelName == "" {
		return nil
	}
	var cfg struct {
		FallbackModels []string `json:"fallback_models"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil
	}
	for _, name := range cfg.FallbackModels {
		if name == modelName {
			return fmt.Errorf("fallback_models: %q is this mapping's own model_name; name a different model", modelName)
		}
	}
	return nil
}

// validateCachePricing checks the cache price multipliers of a mapping's
// extra_config: the prompt-cache read/write pair (read by
// service.CachePricingOf) and the response-cache HIT multiplier (read by
// service.CacheHitMultiplierOf). A value that is not a positive number is
// refused instead of silently falling back to the default: pricing config
// must not be dropped on a typo. Decoded as `any` for the same reason as
// validateRetryConfig.
func validateCachePricing(raw json.RawMessage) error {
	var cp struct {
		CacheReadMultiplier  any `json:"cache_read_multiplier"`
		CacheWriteMultiplier any `json:"cache_write_multiplier"`
		CacheHitMultiplier   any `json:"cache_hit_multiplier"`
	}
	if err := json.Unmarshal(raw, &cp); err != nil {
		return nil // unreachable with `any` fields; same lane rule as the caller
	}
	for _, k := range []struct {
		name  string
		value any
	}{
		{"cache_read_multiplier", cp.CacheReadMultiplier},
		{"cache_write_multiplier", cp.CacheWriteMultiplier},
		{"cache_hit_multiplier", cp.CacheHitMultiplier},
	} {
		if k.value == nil {
			continue
		}
		f, ok := k.value.(float64)
		if !ok {
			return fmt.Errorf("%s: must be a number (got %T)", k.name, k.value)
		}
		if f <= 0 {
			return fmt.Errorf("%s: must be > 0 (got %v)", k.name, f)
		}
	}
	return nil
}

// validateRetryConfig range-checks the flat in-route retry keys of a mapping's
// extra_config (read by parseExtraConfig): num_retries / initial_ms /
// max_backoff_ms must be integers within the bounds ClampRetryConfig enforces
// on read, and backoff_type one of the implemented schedules.
//
// Decoded as `any` on purpose: a typed struct would turn a wrong-typed value
// (e.g. "3") into an unmarshal error, and the "not this validator's lane"
// return in the caller would let it through as a silently-ignored key.
func validateRetryConfig(raw json.RawMessage) error {
	var retry struct {
		NumRetries   any `json:"num_retries"`
		BackoffType  any `json:"backoff_type"`
		InitialMs    any `json:"initial_ms"`
		MaxBackoffMs any `json:"max_backoff_ms"`
	}
	if err := json.Unmarshal(raw, &retry); err != nil {
		return nil // unreachable with `any` fields; same lane rule as the caller
	}
	for _, k := range []struct {
		name  string
		value any
		max   int
	}{
		{"num_retries", retry.NumRetries, provider.RetryMaxNumRetries},
		{"initial_ms", retry.InitialMs, provider.RetryMaxInitialMs},
		{"max_backoff_ms", retry.MaxBackoffMs, provider.RetryMaxBackoffMs},
	} {
		if k.value == nil {
			continue // absent or null: nothing configured
		}
		n, ok := k.value.(float64)
		if !ok || n != math.Trunc(n) {
			return fmt.Errorf("retry: %s must be an integer (got %v)", k.name, k.value)
		}
		if n < 0 || n > float64(k.max) {
			return fmt.Errorf("retry: %s must be within [0, %d] (got %v)", k.name, k.max, k.value)
		}
	}
	switch t := retry.BackoffType.(type) {
	case nil:
	case string:
		if t == "" {
			break // empty selects the default schedule
		}
		for _, known := range provider.RetryBackoffTypes {
			if t == known {
				return nil
			}
		}
		return fmt.Errorf("retry: backoff_type %q is not a supported schedule (allowed: %s)", t, strings.Join(provider.RetryBackoffTypes, ", "))
	default:
		return fmt.Errorf("retry: backoff_type must be a string (got %v)", t)
	}
	return nil
}

func matchesOverrideShape(v any, want string) bool {
	switch want {
	case "number":
		if _, ok := v.(float64); !ok {
			return false
		}
	case "bool":
		if _, ok := v.(bool); !ok {
			return false
		}
	case "string":
		if _, ok := v.(string); !ok {
			return false
		}
	}
	return true
}

func candidatesToRouteResults(cs []RouteCandidate) []*RouteResult {
	out := make([]*RouteResult, len(cs))
	for i, c := range cs {
		out[i] = candidateToRouteResult(c)
	}
	return out
}

func parseCanaryPercent(extraConfig json.RawMessage) int {
	if len(extraConfig) == 0 {
		return 0
	}
	var cfg struct {
		CanaryPercent int `json:"canary_percent"`
	}
	if json.Unmarshal(extraConfig, &cfg) != nil {
		return 0
	}
	if cfg.CanaryPercent < 0 || cfg.CanaryPercent > 100 {
		return 0
	}
	return cfg.CanaryPercent
}

// FallbackConfig controls fine-grained fallback behavior per model mapping.
type FallbackConfig struct {
	MaxRetries   int      `json:"max_retries"`
	RetryOn      []string `json:"retry_on"`
	RetryDelayMs int      `json:"retry_delay_ms"`
}

// extraConfig holds all fields parsed from a model's ExtraConfig JSON.
type extraConfig struct {
	CanaryPercent  int                            `json:"canary_percent"`
	NumRetries     int                            `json:"num_retries"`
	BackoffType    string                         `json:"backoff_type"`
	InitialMs      int                            `json:"initial_ms"`
	MaxBackoffMs   int                            `json:"max_backoff_ms"`
	FallbackModels []string                       `json:"fallback_models"`
	Fallback       FallbackConfig                 `json:"fallback"`
	Guardrails     guardrail.ModelGuardrailConfig `json:"guardrails"`
	// P3a provider guardrails (opt-in, 0 = disabled). Read by the dispatch
	// path (handler callFn) via AcquireDispatchGuard.
	Concurrency int `json:"concurrency"` // max in-flight requests per (provider,model)
	RPM         int `json:"rpm"`         // max requests per minute per (provider,model)
	// M3.2/P3: model-level extension controls. RequestOverrides are admin
	// injection/override of ALLOWED generation params (validated at write
	// time by ValidateModelExtensionConfig); AllowedExtensions opts a route
	// in to forwarding registered dialect params (cost-bearing: enable_thinking
	// bills thinking tokens as output).
	RequestOverrides  map[string]any `json:"request_overrides"`
	AllowedExtensions []string       `json:"allowed_extensions"`
	// ThinkingDialect: where the mapped upstream reads the thinking on/off
	// switch (admission.ThinkingDialects); "" = none declared, and the client's
	// thinking parameter travels as it came.
	ThinkingDialect string `json:"thinking_dialect"`
	// ForwardTopK: forward an Anthropic-inbound top_k to the upstream's
	// OpenAI wire. Off by default — a strict OpenAI-compatible upstream
	// refuses the parameter; a self-hosted engine such as vLLM takes it.
	ForwardTopK bool `json:"forward_top_k"`
	// Responses billing (方案 L2, docs/design/responses-billing-observability.md):
	// service-tier price multipliers and per-call tool prices for /v1/responses
	// settlement. Defaults are neutral (missing multiplier = 1.0, missing tool
	// price = free) so an unset config never changes behavior.
	ServiceTierMultipliers map[string]float64 `json:"service_tier_multipliers"`
	ToolPrices             map[string]float64 `json:"tool_prices"`
}

func parseExtraConfig(raw json.RawMessage) extraConfig {
	var cfg extraConfig
	if len(raw) == 0 {
		return cfg
	}
	json.Unmarshal(raw, &cfg)
	if cfg.CanaryPercent < 0 || cfg.CanaryPercent > 100 {
		cfg.CanaryPercent = 0
	}
	// Same bounds on read as on write: a row that predates the validation, or
	// was edited by hand, must not run unbounded retries or a defeated backoff
	// (a negative initial_ms makes every backoff timer fire immediately).
	rc := provider.ClampRetryConfig(provider.RetryConfig{
		NumRetries:   cfg.NumRetries,
		BackoffType:  cfg.BackoffType,
		InitialMs:    cfg.InitialMs,
		MaxBackoffMs: cfg.MaxBackoffMs,
	})
	cfg.NumRetries, cfg.BackoffType, cfg.InitialMs, cfg.MaxBackoffMs = rc.NumRetries, rc.BackoffType, rc.InitialMs, rc.MaxBackoffMs
	// Same rule on read as on write: a row that predates the validation, or was
	// edited by hand, declares no dialect rather than acting on an unknown one.
	if !admission.ThinkingDialects[cfg.ThinkingDialect] {
		cfg.ThinkingDialect = ""
	}
	return cfg
}

// ParseGuardrailConfig extracts the P3a provider guardrail limits (concurrency,
// rpm) from a model's ExtraConfig JSON. Returns (0, 0) when absent or unparseable.
// Used by the dispatch path to feed service.AcquireDispatchGuard without
// exposing the private extraConfig struct.
func ParseGuardrailConfig(raw json.RawMessage) (concurrency, rpm int) {
	cfg := parseExtraConfig(raw)
	return cfg.Concurrency, cfg.RPM
}

func parseFallbackModels(extraConfig json.RawMessage) []string {
	if len(extraConfig) == 0 {
		return nil
	}
	var cfg struct {
		FallbackModels []string `json:"fallback_models"`
	}
	if json.Unmarshal(extraConfig, &cfg) != nil {
		return nil
	}
	return cfg.FallbackModels
}
