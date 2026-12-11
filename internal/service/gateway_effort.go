package service

import (
	"errors"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
)

// output_config routing (docs/plans/
// 2026-11-25-extension-param-adaptation-checklist.md §6.1, revised
// 2026-12-06 and 2026-12-10).
//
// Candidate eligibility runs BEFORE the fallback engine and BEFORE budget
// reservation, on the EXPANDED chain. Both placement rules come from the
// review record:
//   - the engine truncates the chain by MaxRetries before any closure runs,
//     so a closure-error "skip" would burn attempt slots and leave a candidate
//     that can carry the field beyond the truncation line unreachable — and
//     the error would enter the upstream failure classifier, polluting
//     failover;
//   - the ceiling reservation must see the SAME filtered set, so an expensive
//     candidate that cannot carry the field does not sit ahead of a servable
//     one.

// RequestCarriesEffort reports whether the admitted envelope carries the
// modeled part of output_config (effort and/or format). It is what bypasses
// the response cache and re-authorizes an idempotent replay.
func RequestCarriesEffort(ext *domain.ProtocolExtensions) bool {
	if ext == nil || len(ext.Params) == 0 {
		return false
	}
	raw, ok := ext.Params["anthropic.output_config"]
	return ok && len(raw) > 0
}

// FilterEffortEligibleRoutes splits the expanded candidate chain of a request
// that carries output_config into the routes that can put it on the wire,
// plus recorded skips for the attempts timeline. A request that carries no
// output_config (nil envelope / none on it) passes through unchanged.
//
// output_config forwards BY DEFAULT wherever the upstream can take it — no
// per-route opt-in (operator decisions 2026-12-06 and 2026-12-10):
//   - a native anthropic upstream, whatever its api_version: whether the
//     field is accepted is the upstream's call, and a rejection reaches the
//     client as sent;
//   - an OpenAI-wire adapter whose serialization translates it (effort →
//     reasoning_effort, format → response_format), from either inbound
//     protocol.
//
// An openai-NATIVE carry (reasoning_effort envelope-ized at admission) is
// additionally native on every OpenAI-wire adapter — azure_openai included.
//
// Preferring these routes keeps a mixed pool behaving as it always has. When
// no route can carry the field the request is NOT refused: it goes out on the
// chain as configured, and what the upstream makes of what it receives is the
// upstream's call.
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
	if len(eligible) == 0 {
		return routes, nil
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
// azure_openai joined when it moved onto the shared marshaler (2026-12-09).
var outputConfigTranslatingAdapters = map[string]bool{
	"openai_compatible": true,
	"azure_openai":      true,
	"ollama":            true,
}

// effortSkipReason returns the human-readable reason a candidate cannot put
// output_config on the wire; "" when it can.
func effortSkipReason(r *router.RouteResult, openaiNative bool) string {
	row := r.ProviderRow
	if row == nil {
		return "candidate carries no provider row: cannot forward output_config"
	}
	if routeForwardsOutputConfig(r) {
		return ""
	}
	if openaiNative && openaiWireAdapters[row.AdapterType] {
		// openai-native effort on its native wire — no cross-protocol act,
		// no gate (pre-existing traffic; azure_openai's own lane).
		return ""
	}
	return "adapter family " + row.AdapterType + " cannot forward output_config"
}

// routeForwardsOutputConfig reports whether the candidate forwards
// output_config by default, with no per-route opt-in: a native anthropic
// upstream on any api_version, or an OpenAI-wire adapter whose serialization
// translates it.
func routeForwardsOutputConfig(r *router.RouteResult) bool {
	row := r.ProviderRow
	if row == nil {
		return false
	}
	return row.AdapterType == "anthropic" || outputConfigTranslatingAdapters[row.AdapterType]
}
