package service

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
)

// Phase-1 effort admission (docs/plans/
// 2026-11-25-extension-param-adaptation-checklist.md §6.1).
//
// Candidate eligibility runs BEFORE the fallback engine and BEFORE budget
// reservation, on the EXPANDED chain. Both placement rules come from the
// review record:
//   - the engine truncates the chain by MaxRetries before any closure runs,
//     so a closure-error "skip" would burn attempt slots and leave the only
//     compatible candidate beyond the truncation line unreachable — and the
//     error would enter the upstream failure classifier, polluting failover;
//   - the ceiling reservation must see the SAME filtered set, so an expensive
//     but incompatible candidate cannot push a servable request into 429.

// ErrNoEffortCompatibleRoute is the stable gateway 400 for a request whose
// output_config no expanded candidate can serve. Handlers map it to identical
// body/error_type/log rows (checklist §6.1 "稳定的网关 400").
var ErrNoEffortCompatibleRoute = errors.New("output_config cannot be forwarded to any route for this model: use an Anthropic upstream with api_version 2026-10-21 or an OpenAI-compatible upstream, or remove output_config from the request")

// RequestCarriesEffort reports whether the admitted envelope carries
// output_config (Phase-1: the effort subfield, shape-validated at admission).
func RequestCarriesEffort(ext *domain.ProtocolExtensions) bool {
	if ext == nil || len(ext.Params) == 0 {
		return false
	}
	raw, ok := ext.Params["anthropic.output_config"]
	return ok && len(raw) > 0
}

// FilterEffortEligibleRoutes splits the expanded candidate chain into
// output_config-eligible routes plus recorded skips for the attempts timeline.
// A request that carries no output_config (nil envelope / none on it) passes
// through unchanged.
//
// output_config forwards BY DEFAULT wherever the upstream can take it — no
// per-route opt-in (operator decisions 2026-12-06, checklist §9.4/§9.5):
//   - a native anthropic upstream on a version that accepts the field;
//   - an OpenAI-wire adapter whose serialization translates it (effort →
//     reasoning_effort, format → response_format), from either inbound
//     protocol — the same wire params an openai-native client sends ungated.
//
// An openai-NATIVE carry (reasoning_effort envelope-ized at admission) is
// additionally native on azure_openai (struct field); azure cannot carry the
// anthropic-inbound translation. Every other route is skipped.
func FilterEffortEligibleRoutes(routes []*router.RouteResult, ext *domain.ProtocolExtensions) ([]*router.RouteResult, []FallbackAttempt) {
	if !RequestCarriesEffort(ext) {
		return routes, nil
	}
	openaiNative := ext != nil && ext.SourceProtocol == "openai"
	eligible := make([]*router.RouteResult, 0, len(routes))
	var skips []FallbackAttempt
	for _, r := range routes {
		if reason := effortSkipReason(r, openaiNative); reason != "" {
			skips = append(skips, FallbackAttempt{
				ProviderName:  routeProviderName(r),
				ProviderModel: r.ProviderModel,
				ErrorType:     provider.ErrorType("incompatible_route"),
				Error:         errors.New(reason),
				Skipped:       true,
			})
			continue
		}
		eligible = append(eligible, r)
	}
	return eligible, skips
}

func routeProviderName(r *router.RouteResult) string {
	if r.Provider != nil {
		return r.Provider.Name()
	}
	return ""
}

// openaiWireAdapters are the adapter families that speak the OpenAI chat
// wire natively — an openai-NATIVE effort carry (reasoning_effort envelope-
// ized at admission) is a native param for them and must not gate, or the
// reverse mapping would regress pre-existing azure/ollama traffic (community
// test caught the miss 2026-11-28: the exemption first covered only
// openai_compatible).
var openaiWireAdapters = map[string]bool{
	"openai_compatible": true,
	"azure_openai":      true,
	"ollama":            true,
}

// outputConfigTranslatingAdapters are the OpenAI-wire adapter families whose
// serialization goes through the envelope-aware marshaler, i.e. that can
// carry an anthropic-inbound output_config as reasoning_effort /
// response_format. ollama registers the same OpenAICompatibleProvider;
// azure_openai marshals the struct directly and cannot.
var outputConfigTranslatingAdapters = map[string]bool{
	"openai_compatible": true,
	"ollama":            true,
}

// effortSkipReason returns the human-readable incompatibility of a candidate
// that cannot serve an output_config-carrying request; "" when eligible.
func effortSkipReason(r *router.RouteResult, openaiNative bool) string {
	row := r.ProviderRow
	if row == nil {
		return "candidate carries no provider row: cannot verify output_config support"
	}
	if routeForwardsOutputConfig(r) {
		return ""
	}
	if openaiNative && openaiWireAdapters[row.AdapterType] {
		// openai-native effort on its native wire — no cross-protocol act,
		// no gate (pre-existing traffic; the only lane azure_openai serves).
		return ""
	}
	if row.AdapterType == "anthropic" {
		// The version is the capability: an upstream that does not take the
		// field must not receive it.
		return fmt.Sprintf("api_version %q does not accept output_config", providerAPIVersion(row))
	}
	return "adapter family " + row.AdapterType + " does not forward output_config"
}

// routeForwardsOutputConfig reports whether the candidate forwards
// output_config by default, with no per-route opt-in: a native anthropic
// upstream on a version that accepts it, or an OpenAI-wire adapter whose
// serialization translates it. Shared by the candidate filter and the
// per-candidate param gate, which must agree or the field would be declared
// eligible and then silently stripped before the wire.
func routeForwardsOutputConfig(r *router.RouteResult) bool {
	row := r.ProviderRow
	if row == nil {
		return false
	}
	if outputConfigTranslatingAdapters[row.AdapterType] {
		return true
	}
	return row.AdapterType == "anthropic" && provider.AnthropicVersionSupportsEffort(providerAPIVersion(row))
}

func providerAPIVersion(row *model.Provider) string {
	var cfg struct {
		APIVersion string `json:"api_version"`
	}
	_ = json.Unmarshal(row.ExtraConfig, &cfg)
	return cfg.APIVersion
}
