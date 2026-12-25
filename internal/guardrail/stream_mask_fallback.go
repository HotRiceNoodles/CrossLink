package guardrail

import (
	"context"
	"log/slog"
)

// CtxKeyStrictStream marks a request whose streamed response is checked as a
// whole, whatever the configured stream mode: StreamModeFor answers "strict"
// for it. The request middleware sets it for a response that a mask rule
// applies to while the service streams in window mode.
const CtxKeyStrictStream CtxKey = "guardrail_strict_stream"

// ResponseMaskRule reports whether a response check on this request would
// run a rule whose action is to mask — by the selection Check makes for the
// response direction: direction, model, organization and key, then the
// model's own response checks.
//
// Window-mode streaming can only block: a chunk is with the client before
// the check that reads it, so a mask verdict has nothing left to rewrite and
// the wrapper treats it as a pass. A mask rule therefore took the response
// out of window mode (the default one), where it did nothing at all on
// streamed output — on non-stream responses and in strict mode it masked.
//
// Rules that cannot be loaded are not a "yes": whether a check may run at
// all is then decided by the check itself, under the fail-open setting.
func (s *GuardrailService) ResponseMaskRule(ctx context.Context, req *CheckRequest) bool {
	if err := s.ensureRules(ctx); err != nil {
		slog.Warn("guardrail: mask-rule lookup skipped, rules unavailable", "error", err)
		return false
	}
	s.mu.RLock()
	var candidates []GuardrailRule
	for _, r := range s.rules {
		dirMatch := r.Direction == string(DirectionResponse) || r.Direction == string(DirectionBoth)
		modelMatch := r.ModelFilter == nil || modelInFilter(req.Model, *r.ModelFilter)
		orgMatch := r.OrgID == nil || *r.OrgID == req.OrgID
		if dirMatch && modelMatch && orgMatch && r.matchesKey(req.APIKeyID) && r.Action == "mask" {
			candidates = append(candidates, r)
		}
	}
	s.mu.RUnlock()
	if len(candidates) == 0 {
		return false // the common case, settled without the model's own configuration
	}
	mc := s.getModelConfig(ctx, req.Model)
	if mc != nil && !mc.Enabled {
		return false
	}
	if mc == nil || len(mc.ResponseChecks) == 0 {
		return true
	}
	for _, r := range candidates {
		for _, kind := range mc.ResponseChecks {
			if kind == r.Type {
				return true
			}
		}
	}
	return false
}
