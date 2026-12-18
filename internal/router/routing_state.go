package router

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"github.com/crosslink/internal/model"
)

// Request routing state (migration 000141, docs/design/
// routing-rules-and-channel-strategies.md §3): what the routing rules see of
// one request, and the compute zone the request ends up pinned to.

// ErrZoneUnavailable is returned when a request is pinned to a compute zone
// and no channel labelled with it can serve the model. The request is not
// sent outside the zone: a pinned request fails rather than leaks.
var ErrZoneUnavailable = errors.New("no channel in the required compute zone")

// RequestTraits is what a request shows the routing rules. The traits
// middleware builds it once per request; nothing here is kept after the
// request.
type RequestTraits struct {
	Model string
	// Prompt is every text part of the request; the engine matches against
	// its first MaxTraitPromptRunes runes only.
	Prompt    string
	Headers   http.Header
	ToolCount int
	// UserID is the signed-in caller behind the key (0 = none).
	UserID int64
	// Scope is the key's organization, team and project.
	Scope model.CallerScope
}

// MaxTraitPromptRunes bounds the request text a rule is matched against.
// Long prompts are matched on their prefix.
const MaxTraitPromptRunes = 32 * 768

type routingStateCtxKey struct{}

// routingState is the mutable, request-scoped routing state. It lives on the
// context by pointer, so the guardrail middleware, the traits middleware and
// the resolver all see one object however many times the context is wrapped.
type routingState struct {
	mu sync.Mutex
	// traits is set once, by the traits middleware.
	traits *RequestTraits
	// zone is the compute zone the request is pinned to; the first pin
	// stands (zoneRuleID / zoneRule name the rule that pinned it).
	zone       string
	zoneRuleID int64
	zoneRule   string
	// decisions memoizes the rule outcome per requested model name, so the
	// repeated Resolve calls of one request (handler, gateway service,
	// fallback chain) evaluate a model's rules — its regexes included — once.
	decisions map[string]RoutingDecision
	// labels is the classifier's answer, once the request asked for it;
	// labelsDone tells "asked, nothing to record" from "not asked".
	labels     LabelResult
	labelsDone bool
	// labelSink receives the classification the ledger keeps; set by the
	// traits middleware, nil when no one listens (the admin's simulator).
	labelSink func(LabelTrace)
}

// ContextWithLabelSink returns ctx with the sink the engine hands the
// request's classification to — once per request, on the calling goroutine.
func ContextWithLabelSink(ctx context.Context, sink func(LabelTrace)) context.Context {
	ctx, s := withState(ctx)
	s.mu.Lock()
	s.labelSink = sink
	s.mu.Unlock()
	return ctx
}

func stateFrom(ctx context.Context) *routingState {
	if v, ok := ctx.Value(routingStateCtxKey{}).(*routingState); ok {
		return v
	}
	return nil
}

func withState(ctx context.Context) (context.Context, *routingState) {
	if s := stateFrom(ctx); s != nil {
		return ctx, s
	}
	s := &routingState{}
	return context.WithValue(ctx, routingStateCtxKey{}, s), s
}

// ContextWithRequestTraits returns ctx carrying the request's traits, from
// which the routing rules are evaluated. Without traits no rule runs.
func ContextWithRequestTraits(ctx context.Context, t RequestTraits) context.Context {
	ctx, s := withState(ctx)
	s.mu.Lock()
	s.traits = &t
	s.mu.Unlock()
	return ctx
}

// RequestTraitsFrom returns the traits on ctx; ok is false when the request
// carries none.
func RequestTraitsFrom(ctx context.Context) (RequestTraits, bool) {
	s := stateFrom(ctx)
	if s == nil {
		return RequestTraits{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.traits == nil {
		return RequestTraits{}, false
	}
	return *s.traits, true
}

// ContextWithZonePin returns ctx with the request pinned to a compute zone,
// and reports whether the request is pinned to that zone afterwards: the
// first pin stands, so a later pin to another zone leaves the earlier one in
// place. ruleID is 0 for a pin that no routing rule made (a guardrail
// reroute), which names itself in rule.
func ContextWithZonePin(ctx context.Context, zone string, ruleID int64, rule string) (context.Context, bool) {
	if zone == "" {
		return ctx, false
	}
	ctx, s := withState(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.zone != "" {
		return ctx, s.zone == zone
	}
	s.zone, s.zoneRuleID, s.zoneRule = zone, ruleID, rule
	return ctx, true
}

// ZonePinFrom returns the zone the request is pinned to and the rule that
// pinned it. An empty zone means the request is free to go anywhere.
func ZonePinFrom(ctx context.Context) (zone string, ruleID int64, rule string) {
	s := stateFrom(ctx)
	if s == nil {
		return "", 0, ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.zone, s.zoneRuleID, s.zoneRule
}

// memoizedDecision returns the rule decision an earlier Resolve in this
// request recorded for modelName. Only requests that carry a state holder
// (the traits middleware puts one on) can have memoized anything.
func memoizedDecision(ctx context.Context, modelName string) (RoutingDecision, bool) {
	s := stateFrom(ctx)
	if s == nil {
		return RoutingDecision{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.decisions[modelName]
	return d, ok
}

// memoizeDecision records the rule decision for modelName. The memo lives
// only as long as the request state does.
func memoizeDecision(ctx context.Context, modelName string, d RoutingDecision) {
	s := stateFrom(ctx)
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.decisions == nil {
		s.decisions = make(map[string]RoutingDecision)
	}
	s.decisions[modelName] = d
}

// memoizedLabels returns the classification an earlier Decide in this request
// recorded. ok is false until the request has asked the classifier once.
func memoizedLabels(ctx context.Context) (LabelResult, bool) {
	s := stateFrom(ctx)
	if s == nil {
		return LabelResult{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.labels, s.labelsDone
}

// memoizeLabels records the request's classification — a zero result when
// nothing applied — so the classifier is asked at most once per request.
func memoizeLabels(ctx context.Context, res LabelResult) {
	s := stateFrom(ctx)
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.labels, s.labelsDone = res, true
}

// emitLabelTrace hands the classification to the request's sink, if it has one.
func emitLabelTrace(ctx context.Context, t LabelTrace) {
	s := stateFrom(ctx)
	if s == nil {
		return
	}
	s.mu.Lock()
	sink := s.labelSink
	s.mu.Unlock()
	if sink != nil {
		sink(t)
	}
}
