package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/pricing"
)

// Rule engine (migration 000141, docs/design/
// routing-rules-and-channel-strategies.md §3): the request-side half of the
// routing rules. Evaluation lives in the community repo; the admin API that
// writes the rules is the commercial overlay's, on the same pattern as the
// pricing rules. With no rules the engine idles: no request body is read,
// no regex runs, and the resolver behaves exactly as before.

// RuleRepo is the rule source of the engine; *repository.RoutingRuleRepo
// implements it. ListActive returns the rules in force for an org — its own
// plus the platform-level ones — enabled, in evaluation order.
type RuleRepo interface {
	ListActive(ctx context.Context, orgID int64) ([]model.RoutingRule, error)
}

// ruleSetTTL is how long one org's compiled rule set serves requests before a
// reload: the resolver's TTL. A rule edit takes effect on this instance
// through RuleEngine.Invalidate; other instances after the TTL.
const ruleSetTTL = 30 * time.Second

// ruleLookupTimeout bounds one rule-set load, like the resolver's own lookup
// bound: Active is on every gateway request's path, so a stalled DB must
// delay a request by at most this much and never fail it.
const ruleLookupTimeout = 2 * time.Second

// ruleFailureTTL is how long a failed rule-set load is remembered as "no
// rules": long enough that a stalled database is not re-queried on every
// request, short enough that recovery is near-immediate.
const ruleFailureTTL = 3 * time.Second

// compiledRule is one stored rule in the form evaluation runs at: the JSON
// columns decoded and the regexes compiled once per load instead of once per
// request.
type compiledRule struct {
	rule     model.RoutingRule
	patterns []string
	conds    []compiledCondition
	// hasLabel: a label condition is among the conditions, so the request's
	// classification decides whether this rule can match at all.
	hasLabel bool
}

// compiledCondition is one condition plus what its evaluation would otherwise
// recompute per request: the compiled regex and the lowercased keyword set.
type compiledCondition struct {
	cond model.RuleCondition
	re   *regexp.Regexp
	// lowerValues carries the keyword values lowercased; keyword matching is
	// case-insensitive against the lowercased prompt.
	lowerValues []string
}

// ruleSet is one org's compiled rules with their cache expiry.
type ruleSet struct {
	rules  []compiledRule
	expire time.Time
}

// RuleEngine evaluates the routing rules of one organization against a
// request's traits. Safe for concurrent use.
type RuleEngine struct {
	repo RuleRepo
	ttl  time.Duration
	// labeler classifies requests for label conditions; nil = labels off.
	labeler Labeler
	// cache: org id -> *ruleSet, the per-org TTL cache wildcard.go keeps for
	// its mappings. A failed load is held for ruleFailureTTL only (see set),
	// so recovery is near-immediate.
	cache sync.Map
	// flights collapses concurrent cold loads of one org into one DB query.
	flights flightGroup[[]compiledRule]
}

func NewRuleEngine(repo RuleRepo) *RuleEngine {
	return &RuleEngine{repo: repo, ttl: ruleSetTTL}
}

// SetLabeler installs the classifier hook (000144). nil (the default) keeps
// labels off: label conditions hold for no request and no classification is
// made, so a deployment without a classifier runs exactly as before.
func (e *RuleEngine) SetLabeler(l Labeler) {
	e.labeler = l
}

// Active reports whether the org (or the platform, on its behalf) has any
// usable rule, or a classifier that samples its requests. The traits
// middleware asks this on EVERY gateway request, so it answers from the cache
// when fresh and bounds the load when not — the common case (no rules and no
// classifiers anywhere) must cost nothing beyond one map read. A load failure
// reads as "no rules": rules must never fail a request.
func (e *RuleEngine) Active(orgID int64) bool {
	if e == nil || e.repo == nil {
		return false
	}
	if len(e.set(context.Background(), orgID)) > 0 {
		return true
	}
	return e.labeler != nil && e.labeler.Active(orgID)
}

// set returns the org's compiled rule set, cached for the TTL and loaded
// through a single flight. A load failure means "no rules" for this request
// plus one warning; it is never an error on the request path. The failure is
// remembered for a short while, so a stalled database costs one bounded
// lookup per org per ruleFailureTTL instead of one per request — the same
// negative cache the resolver keeps for its own lookups.
func (e *RuleEngine) set(ctx context.Context, orgID int64) []compiledRule {
	if rules, ok := e.fresh(orgID); ok {
		return rules
	}
	rules, err := e.flights.do(ctx, strconv.FormatInt(orgID, 10), func(lctx context.Context) ([]compiledRule, error) {
		// A caller can read the cache, lose the CPU, and enter here after
		// another flight for this org has loaded and retired: the entry is
		// filled, and loading again would be a second query for nothing.
		if rules, ok := e.fresh(orgID); ok {
			return rules, nil
		}
		lctx, cancel := context.WithTimeout(lctx, ruleLookupTimeout)
		defer cancel()
		rows, err := e.repo.ListActive(lctx, orgID)
		if err != nil {
			return nil, err
		}
		compiled := compileRules(rows)
		e.cache.Store(orgID, &ruleSet{rules: compiled, expire: time.Now().Add(e.ttl)})
		return compiled, nil
	})
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			slog.Warn("routing rules unavailable; request proceeds unrouted", "org_id", orgID, "error", err)
			e.cache.Store(orgID, &ruleSet{expire: time.Now().Add(ruleFailureTTL)})
		}
		return nil
	}
	return rules
}

// fresh returns the org's cached rule set while it has not expired. An
// expired entry is dropped on the way out.
func (e *RuleEngine) fresh(orgID int64) ([]compiledRule, bool) {
	v, ok := e.cache.Load(orgID)
	if !ok {
		return nil, false
	}
	rs := v.(*ruleSet)
	if time.Now().Before(rs.expire) {
		return rs.rules, true
	}
	e.cache.Delete(orgID)
	return nil, false
}

// Invalidate drops one org's cached rule set (0 = the platform-level set the
// org-less requests evaluate); the wildcard -1 drops every org, which is
// what an edit to a GLOBAL rule needs — every org's cached set embeds it.
func (e *RuleEngine) Invalidate(orgID int64) {
	if orgID < 0 {
		e.cache.Range(func(k, _ any) bool {
			e.cache.Delete(k)
			return true
		})
		return
	}
	e.cache.Delete(orgID)
}

// compileRules turns stored rows into the evaluation form, skipping a row
// that no longer validates (it may have been edited by hand after the write
// validation shipped): a stored rule that cannot be compiled is dropped with
// a warning, never a panic.
func compileRules(rows []model.RoutingRule) []compiledRule {
	rules := make([]compiledRule, 0, len(rows))
	for i := range rows {
		r := &rows[i]
		if err := model.ValidateRoutingRule(r); err != nil {
			slog.Warn("routing rule skipped (fails validation at load)", "rule_id", r.ID, "rule_name", r.Name, "error", err)
			continue
		}
		cr := compiledRule{rule: *r, patterns: r.PatternList()}
		for _, c := range r.ConditionList() {
			cc := compiledCondition{cond: c}
			switch c.Type {
			case model.RuleConditionRegex:
				re, err := regexp.Compile(c.Value)
				if err != nil {
					// ValidateRoutingRule compiled it above; defensive, since
					// a regex that cannot compile must not take the request down.
					slog.Warn("routing rule condition skipped (regex does not compile)", "rule_id", r.ID, "error", err)
					continue
				}
				cc.re = re
			case model.RuleConditionKeyword, model.RuleConditionLabel:
				cc.lowerValues = make([]string, len(c.Values))
				for j, v := range c.Values {
					cc.lowerValues[j] = strings.ToLower(v)
				}
			case model.RuleConditionTaskTag:
				cc.cond.Value = strings.TrimSpace(c.Value)
			}
			cr.hasLabel = cr.hasLabel || c.Type == model.RuleConditionLabel
			cr.conds = append(cr.conds, cc)
		}
		rules = append(rules, cr)
	}
	return rules
}

// RoutingDecision is what the rules decided about one model of one request.
// Action is "" when no rule matched. Zone is the zone in effect after the
// decision — read from the request's state holder, so a guardrail reroute
// that pinned before the rules ran shows here even when no rule matched.
type RoutingDecision struct {
	RuleID       int64
	RuleName     string
	Action       string
	Zone         string
	ZoneRuleID   int64
	ZoneRuleName string
	// Target is the model to resolve (a rewrite); "" = resolve the requested
	// name. The pin, when any, still applies to the target's routes.
	Target string
}

// RoutingTrace is what the ledger records of a decision: the rule that shaped
// the request and the compute zone in effect after it.
type RoutingTrace struct {
	RuleID int64
	Rule   string
	Zone   string
}

// Trace is the ledger's account of the decision. It names the rule that SHAPED
// the request: a rewrite (applied on top of a guardrail's pin) or a pin of its
// own. A pin_zone rule under an earlier pin shaped nothing — that pin stood —
// so the earlier pin is named (a guardrail: id 0), not a rule whose zone the
// request visibly did not go to.
func (d RoutingDecision) Trace() RoutingTrace {
	return traceRule(d, d.Zone, d.ZoneRuleID, d.ZoneRuleName)
}

func traceRule(d RoutingDecision, zone string, zoneRuleID int64, zoneRule string) RoutingTrace {
	ruleID, rule := zoneRuleID, zoneRule
	if d.RuleID != 0 && (d.Action == model.RuleActionRewriteModel || zoneRule == "") {
		ruleID, rule = d.RuleID, d.RuleName
	}
	return RoutingTrace{RuleID: ruleID, Rule: rule, Zone: zone}
}

// Decide evaluates the org's rules top-down for modelName; the first match
// wins. It returns the zero decision when the request carries no traits (the
// traits middleware did not run — no rules may run either) or the engine has
// no active rule. One request evaluates a given model once: the outcome is
// memoized on the request's state holder, so the handler, the gateway
// service and the fallback chain all see one consistent decision.
func (e *RuleEngine) Decide(ctx context.Context, modelName string, orgID int64) RoutingDecision {
	if e == nil || e.repo == nil {
		return RoutingDecision{}
	}
	traits, ok := RequestTraitsFrom(ctx)
	if !ok {
		return RoutingDecision{}
	}
	if d, ok := memoizedDecision(ctx, modelName); ok {
		return d
	}
	d := e.evaluate(ctx, e.set(ctx, orgID), modelName, traits, orgID, false)
	memoizeDecision(ctx, modelName, d)
	return d
}

// ruleEval is everything a rule's conditions are matched against, prepared
// once per evaluation and not once per rule.
type ruleEval struct {
	traits RequestTraits
	// prompt is truncated to the matched prefix, lowerPrompt is the
	// lowercased copy the keyword conditions scan, estimate the input
	// estimate the context_length conditions count.
	prompt      string
	lowerPrompt string
	estimate    int
	// labels is the request's classification; the zero result has no labels.
	labels LabelResult
	// enforcing reads a shadow classifier's labels as if it were enforcing:
	// the shadow's would-match. On the request path it is false — a shadow
	// classifier records and never decides.
	enforcing bool
}

// evaluate runs the rules against one request, pinning a matching rule's
// zone on the request's state holder (first pin stands) and reporting the
// zone in effect afterwards. The request is classified before the first
// rule: a rule with a label condition needs the labels, and a classifier
// that samples (shadow mode) is asked even when no rule reads a label yet —
// that is how it gathers its evidence before anyone writes a rule on it.
func (e *RuleEngine) evaluate(ctx context.Context, rules []compiledRule, modelName string, traits RequestTraits, orgID int64, probe bool) RoutingDecision {
	// The text traits are prepared once per evaluation, not once per rule:
	// prompt truncation to the matched prefix, and the lowercased copy the
	// keyword conditions scan.
	prompt := traits.Prompt
	if runes := []rune(prompt); len(runes) > MaxTraitPromptRunes {
		prompt = string(runes[:MaxTraitPromptRunes])
	}
	ev := ruleEval{
		traits:      traits,
		prompt:      prompt,
		lowerPrompt: strings.ToLower(prompt),
		estimate:    pricing.InputEstimate(ctx),
	}
	labels, trace := e.classify(ctx, modelName, &ev, orgID, probe)
	ev.labels = labels

	d := RoutingDecision{}
	for i := range rules {
		cr := &rules[i]
		if !ruleModelMatches(cr.patterns, modelName) {
			continue
		}
		if failed := matchConditions(cr, ev); len(failed) > 0 {
			continue
		}
		d.RuleID, d.RuleName, d.Action = cr.rule.ID, cr.rule.Name, cr.rule.ActionType
		switch cr.rule.ActionType {
		case model.RuleActionPinZone:
			// The state holder is on the context by pointer, so the pin
			// lands on every context this request wraps. A guardrail that
			// pinned earlier keeps its zone: first pin stands.
			ContextWithZonePin(ctx, cr.rule.ActionValue, cr.rule.ID, cr.rule.Name)
		case model.RuleActionRewriteModel:
			d.Target = cr.rule.ActionValue
		}
		break
	}
	d.Zone, d.ZoneRuleID, d.ZoneRuleName = ZonePinFrom(ctx)

	if trace != nil {
		if trace.Error == "" && trace.Shadow() {
			trace.WouldMatch = wouldMatch(rules, modelName, &ev, d)
		}
		emitLabelTrace(ctx, *trace)
	}
	return d
}

// classify asks the labeler for the request's classification, at most once
// per request (memoized on the state holder). The returned trace is non-nil
// only for the call that did the asking and got something to record; the
// caller completes it with the decision and hands it to the ledger's sink.
func (e *RuleEngine) classify(ctx context.Context, modelName string, ev *ruleEval, orgID int64, probe bool) (LabelResult, *LabelTrace) {
	if e.labeler == nil || (!probe && !e.labeler.Active(orgID)) {
		return LabelResult{}, nil
	}
	if res, ok := memoizedLabels(ctx); ok {
		return res, nil
	}
	res, err := e.labeler.Labels(ctx, orgID, LabelRequest{
		Model: modelName, Prompt: ev.prompt, Headers: ev.traits.Headers,
		ContextLength: ev.estimate, ToolCount: ev.traits.ToolCount, Probe: probe,
	})
	if res.ClassifierID == 0 {
		// Nothing to record: no classifier covers the model, the request was
		// not sampled, or there was no text. Remembered, so the fallback
		// chain's later resolves do not ask again.
		memoizeLabels(ctx, LabelResult{})
		return LabelResult{}, nil
	}
	memoizeLabels(ctx, res)
	trace := &LabelTrace{LabelResult: res}
	if err != nil {
		// A classifier that did not answer costs its label conditions their
		// labels — they fail, the other rules decide. Never the request.
		trace.Error = err.Error()
		slog.Warn("routing classifier did not answer; label conditions skipped", "classifier_id", res.ClassifierID, "error", err)
	}
	return res, trace
}

// wouldMatch reports the first rule, in evaluation order, whose conditions
// all hold against a shadow classifier's labels read as enforcing.
func wouldMatch(rules []compiledRule, modelName string, ev *ruleEval, d RoutingDecision) *WouldMatch {
	whatIf := *ev
	whatIf.enforcing = true
	for i := range rules {
		cr := &rules[i]
		if !cr.hasLabel || !ruleModelMatches(cr.patterns, modelName) {
			continue
		}
		if len(matchConditions(cr, whatIf)) == 0 {
			return &WouldMatch{
				RuleID: cr.rule.ID, RuleName: cr.rule.Name,
				ActionType: cr.rule.ActionType, ActionValue: cr.rule.ActionValue,
				DecidedRuleID: d.RuleID,
			}
		}
	}
	return nil
}

// ruleModelMatches applies the rule's model filter: no pattern = every
// model, otherwise the requested name must match one pattern.
func ruleModelMatches(patterns []string, modelName string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, p := range patterns {
		if MatchModelPattern(p, modelName) {
			return true
		}
	}
	return false
}

// matchConditions reports which of the rule's conditions failed, as
// human-readable strings ("conditions[2] (regex)") for the simulate API;
// evaluation is the same loop, so the request path and the admin's online
// simulator can never drift. Every condition must hold.
func matchConditions(cr *compiledRule, ev ruleEval) []string {
	var failed []string
	for i := range cr.conds {
		cc := &cr.conds[i]
		ok := false
		switch cc.cond.Type {
		case model.RuleConditionKeyword:
			for _, v := range cc.lowerValues {
				if strings.Contains(ev.lowerPrompt, v) {
					ok = true
					break
				}
			}
		case model.RuleConditionRegex:
			ok = cc.re != nil && cc.re.MatchString(ev.prompt)
		case model.RuleConditionHeader:
			ok = headerCondition(&cc.cond, ev.traits.Headers)
		case model.RuleConditionTaskTag:
			ok = taskTagCondition(&cc.cond, ev.traits.Headers)
		case model.RuleConditionUser:
			ok = int64In(cc.cond.IDs, ev.traits.UserID)
		case model.RuleConditionTeam:
			ok = int64In(cc.cond.IDs, ev.traits.Scope.TeamID)
		case model.RuleConditionProject:
			ok = int64In(cc.cond.IDs, ev.traits.Scope.ProjectID)
		case model.RuleConditionContextLength:
			ok = countIn(&cc.cond, ev.estimate)
		case model.RuleConditionToolCount:
			ok = countIn(&cc.cond, ev.traits.ToolCount)
		case model.RuleConditionLabel:
			ok = labelCondition(&cc.cond, ev.labels, ev.enforcing)
		}
		if !ok {
			failed = append(failed, fmt.Sprintf("conditions[%d] (%s)", i, cc.cond.Type))
		}
	}
	return failed
}

// labelCondition reports whether the classifier's label Name holds one of the
// condition's values (case-insensitive). A shadow classifier's labels match
// nothing on the request path — unless enforcing is set, for the shadow's
// would-match. A low-confidence label is absent from Labels, so it fails
// here: that is the classifier's confidence floor at work.
func labelCondition(c *model.RuleCondition, labels LabelResult, enforcing bool) bool {
	if (labels.Shadow() && !enforcing) || labels.Labels == nil {
		return false
	}
	v, found := labels.Labels[c.Name]
	if !found {
		return false
	}
	v = strings.ToLower(v)
	for _, want := range c.Values {
		if strings.ToLower(want) == v {
			return true
		}
	}
	return false
}

// headerCondition evaluates a header condition; the name is looked up
// case-insensitively. op "" reads as eq.
func headerCondition(c *model.RuleCondition, h http.Header) bool {
	v, found := headerValue(h, c.Name)
	switch c.Op {
	case "exists":
		return found
	case "contains":
		return found && strings.Contains(strings.ToLower(v), strings.ToLower(c.Value))
	default: // eq
		return found && strings.EqualFold(v, c.Value)
	}
}

// taskTagCondition is header name X-Task-Type eq value, trimmed: the tag a
// coding agent stamps its calls with. The rule's value was trimmed at load.
func taskTagCondition(c *model.RuleCondition, h http.Header) bool {
	v, found := headerValue(h, "X-Task-Type")
	return found && strings.EqualFold(strings.TrimSpace(v), c.Value)
}

// headerValue finds the first value of name regardless of the case either
// side used (http.Header.Get canonicalizes only the lookup key).
func headerValue(h http.Header, name string) (string, bool) {
	if h == nil {
		return "", false
	}
	for k, vs := range h {
		if len(vs) > 0 && strings.EqualFold(k, name) {
			return vs[0], true
		}
	}
	return "", false
}

func int64In(ids []int64, id int64) bool {
	for _, one := range ids {
		if one == id {
			return true
		}
	}
	return false
}

// countIn reports whether n sits in the condition's [min, max]; nil or 0 =
// unbounded on that side (a form that sends max: 0 means "no upper bound",
// the documented shape). An unknown count (n = 0) is not evidence: a range
// with a positive lower edge needs a number to compare against, and does
// not match one.
func countIn(c *model.RuleCondition, n int) bool {
	if c.Min != nil && *c.Min > 0 && *c.Min > int64(n) {
		return false
	}
	if c.Max != nil && *c.Max > 0 && int64(n) > *c.Max {
		return false
	}
	return true
}

// SimulateInput is one what-if evaluation for the admin's online simulator.
// It mirrors RequestTraits, built from the admin's fields instead of a live
// request.
type SimulateInput struct {
	OrgID       int64
	Model       string
	Prompt      string
	Headers     http.Header
	UserID      int64
	TeamID      int64
	ProjectID   int64
	InputTokens int
	ToolCount   int
}

// SimulateStep is one rule's outcome in a simulation, everything the admin
// UI needs to explain a hit or a miss.
type SimulateStep struct {
	RuleID   int64  `json:"rule_id"`
	RuleName string `json:"rule_name"`
	Priority int    `json:"priority"`
	Status   int16  `json:"status"`
	// Scope is "global" for a platform-level rule (org_id 0), "org" otherwise.
	Scope    string   `json:"scope"`
	ModelHit bool     `json:"model_hit"`
	Matched  bool     `json:"matched"`
	Failed   []string `json:"failed,omitempty"`
	// WouldMatch: the rule reads a label, the classifier is in shadow mode,
	// and the rule's conditions all hold against the shadow labels — what it
	// would decide the day the classifier is switched to enforcing.
	WouldMatch bool `json:"would_match,omitempty"`
}

// SimulateResult reports every rule's outcome plus the final decision.
type SimulateResult struct {
	Steps    []SimulateStep  `json:"steps"`
	Decision RoutingDecision `json:"decision"`
	// Labels is the classifier's answer to the simulated request; nil when
	// the org has no classifier covering the model. LabelError is why the
	// labels are absent although one was asked.
	Labels     *LabelResult `json:"labels,omitempty"`
	LabelError string       `json:"label_error,omitempty"`
}

// Simulate evaluates the org's CURRENT rules (fresh from the repo, never a
// stale cache) against the given input. It builds its own state holder, so
// nothing the caller's request carries is read or pinned. The error is the
// repo's: an admin tool may surface it, the request path may not.
func (e *RuleEngine) Simulate(ctx context.Context, in SimulateInput) (SimulateResult, error) {
	if e == nil || e.repo == nil {
		return SimulateResult{}, nil
	}
	lctx, cancel := context.WithTimeout(ctx, ruleLookupTimeout)
	rows, err := e.repo.ListActive(lctx, in.OrgID)
	cancel()
	if err != nil {
		return SimulateResult{}, err
	}
	rules := compileRules(rows)

	traits := RequestTraits{
		Model:     in.Model,
		Prompt:    in.Prompt,
		Headers:   in.Headers,
		ToolCount: in.ToolCount,
		UserID:    in.UserID,
		Scope:     model.CallerScope{OrgID: in.OrgID, TeamID: in.TeamID, ProjectID: in.ProjectID},
	}
	// A state holder of our own: the simulated pin lands here and nowhere
	// else, and no live request's pin can leak into the result.
	sctx := ContextWithRequestTraits(context.Background(), traits)

	prompt := traits.Prompt
	if runes := []rune(prompt); len(runes) > MaxTraitPromptRunes {
		prompt = string(runes[:MaxTraitPromptRunes])
	}
	ev := ruleEval{
		traits: traits, prompt: prompt, lowerPrompt: strings.ToLower(prompt), estimate: in.InputTokens,
	}
	// A probe asks the org's classifier whatever its sampling would keep:
	// the admin wants to know what it says about this request. Its failure
	// is reported, not raised — the rules still evaluate, the label
	// conditions fail as they would on a live request.
	res := SimulateResult{Steps: make([]SimulateStep, 0, len(rules))}
	labels, trace := e.classify(sctx, in.Model, &ev, in.OrgID, true)
	ev.labels = labels
	if trace != nil {
		res.Labels = &labels
		res.LabelError = trace.Error
	}

	for i := range rules {
		cr := &rules[i]
		step := SimulateStep{
			RuleID:   cr.rule.ID,
			RuleName: cr.rule.Name,
			Priority: cr.rule.Priority,
			Status:   cr.rule.Status,
			Scope:    cr.rule.Scope(),
		}
		step.ModelHit = ruleModelMatches(cr.patterns, in.Model)
		if step.ModelHit {
			if failed := matchConditions(cr, ev); len(failed) == 0 {
				step.Matched = true
			} else {
				step.Failed = failed
			}
			whatIf := ev
			whatIf.enforcing = true
			step.WouldMatch = cr.hasLabel && ev.labels.Shadow() && len(matchConditions(cr, whatIf)) == 0
		} else {
			step.Failed = []string{"model_patterns"}
		}
		res.Steps = append(res.Steps, step)
		// Unlike the request path the loop continues after a match, so the
		// admin sees why a LOWER rule never fired.
		if step.Matched && res.Decision.RuleID == 0 {
			res.Decision.RuleID, res.Decision.RuleName, res.Decision.Action = cr.rule.ID, cr.rule.Name, cr.rule.ActionType
			switch cr.rule.ActionType {
			case model.RuleActionPinZone:
				ContextWithZonePin(sctx, cr.rule.ActionValue, cr.rule.ID, cr.rule.Name)
			case model.RuleActionRewriteModel:
				res.Decision.Target = cr.rule.ActionValue
			}
		}
	}
	res.Decision.Zone, res.Decision.ZoneRuleID, res.Decision.ZoneRuleName = ZonePinFrom(sctx)
	return res, nil
}
