package router

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/pricing"
	"github.com/crosslink/internal/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

// fakeRuleRepo serves a fixed rule list and counts its loads, so tests can
// tell a cache hit from a reload.
type fakeRuleRepo struct {
	rules []model.RoutingRule
	err   error
	calls atomic.Int32
}

func (f *fakeRuleRepo) ListActive(context.Context, int64) ([]model.RoutingRule, error) {
	f.calls.Add(1)
	return f.rules, f.err
}

// zoneRule builds an enabled, pattern-less rule; conditions are attached via
// condSet.
func zoneRule(id int64, orgID int64, name, zone string, priority int, conds ...model.RuleCondition) model.RoutingRule {
	r := model.RoutingRule{
		ID: id, OrgID: orgID, Name: name, Status: 1, Priority: priority,
		ActionType: model.RuleActionPinZone, ActionValue: zone,
	}
	r.SetPatternList(nil)
	r.SetConditionList(conds)
	return r
}

func rewriteRule(id int64, name, target string, patterns ...string) model.RoutingRule {
	r := model.RoutingRule{
		ID: id, OrgID: 7, Name: name, Status: 1, Priority: 50,
		ActionType: model.RuleActionRewriteModel, ActionValue: target,
	}
	r.SetPatternList(patterns)
	r.SetConditionList(nil)
	return r
}

func traitsWithPrompt(prompt string) RequestTraits {
	return RequestTraits{Prompt: prompt, Headers: http.Header{}, Scope: model.CallerScope{OrgID: 7, TeamID: 3, ProjectID: 5}, UserID: 9}
}

// ruleCtx returns a context carrying the traits, i.e. one a rule can read
// and pin.
func ruleCtx(traits RequestTraits) context.Context {
	return ContextWithRequestTraits(context.Background(), traits)
}

func TestRuleEngine_DecideNoTraitsNoRules(t *testing.T) {
	t.Parallel()
	repo := &fakeRuleRepo{rules: []model.RoutingRule{zoneRule(1, 0, "pin", model.ComputeZoneInternalOwned, 10)}}
	e := NewRuleEngine(repo)

	// No traits on the context: nothing evaluates, nothing loads.
	d := e.Decide(context.Background(), "glm-5", 7)
	assert.Equal(t, RoutingDecision{}, d)
	assert.Zero(t, repo.calls.Load(), "no traits means no DB read")

	// Traits but the org has no rule: zero decision, one load.
	empty := NewRuleEngine(&fakeRuleRepo{})
	d = empty.Decide(ruleCtx(traitsWithPrompt("hello")), "glm-5", 7)
	assert.Equal(t, RoutingDecision{}, d)

	// nil engine and nil repo are safe by contract.
	assert.False(t, (*RuleEngine)(nil).Active(7))
	assert.Equal(t, RoutingDecision{}, (*RuleEngine)(nil).Decide(context.Background(), "m", 7))
	assert.False(t, NewRuleEngine(nil).Active(7))
}

func TestRuleEngine_PinZoneAndPrecedence(t *testing.T) {
	t.Parallel()
	repo := &fakeRuleRepo{rules: []model.RoutingRule{
		zoneRule(1, 7, "keyword-external", model.ComputeZoneExternalCloud, 10,
			model.RuleCondition{Type: model.RuleConditionKeyword, Values: []string{"PUBLIC-DATA"}}),
		zoneRule(2, 7, "always-internal", model.ComputeZoneInternalOwned, 20),
	}}
	e := NewRuleEngine(repo)

	// First match wins: the keyword rule (external) beats the catch-all.
	ctx := ruleCtx(traitsWithPrompt("please process public-data"))
	d := e.Decide(ctx, "glm-5", 7)
	assert.Equal(t, int64(1), d.RuleID)
	assert.Equal(t, "keyword-external", d.RuleName)
	assert.Equal(t, model.RuleActionPinZone, d.Action)
	assert.Equal(t, model.ComputeZoneExternalCloud, d.Zone)
	assert.Equal(t, int64(1), d.ZoneRuleID)

	// The pin landed on the request's state holder — the resolver reads it
	// from there, not from the decision.
	zone, id, name := ZonePinFrom(ctx)
	assert.Equal(t, model.ComputeZoneExternalCloud, zone)
	assert.Equal(t, int64(1), id)
	assert.Equal(t, "keyword-external", name)

	// No keyword, no first rule: the catch-all pins internal.
	ctx2 := ruleCtx(traitsWithPrompt("nothing special"))
	d2 := e.Decide(ctx2, "glm-5", 7)
	assert.Equal(t, int64(2), d2.RuleID)
	assert.Equal(t, model.ComputeZoneInternalOwned, d2.Zone)

	// A guardrail pinned first: the rule matched later never overrides it,
	// and the decision reports the guardrail as the zone in effect.
	ctx3 := ruleCtx(traitsWithPrompt("public-data leak"))
	pinned, took := ContextWithZonePin(ctx3, model.ComputeZoneInternalOwned, 0, "guardrail:sensitive-data")
	require.NotNil(t, pinned)
	require.True(t, took)
	d3 := e.Decide(ctx3, "glm-5", 7)
	assert.Equal(t, int64(1), d3.RuleID, "the rule still matched")
	assert.Equal(t, model.ComputeZoneInternalOwned, d3.Zone, "the guardrail's pin stands")
	assert.Equal(t, int64(0), d3.ZoneRuleID)
	assert.Equal(t, "guardrail:sensitive-data", d3.ZoneRuleName)
}

func TestRuleEngine_ConditionMatrix(t *testing.T) {
	t.Parallel()
	mk := func(conds ...model.RuleCondition) *RuleEngine {
		return NewRuleEngine(&fakeRuleRepo{rules: []model.RoutingRule{
			zoneRule(1, 7, "cond", model.ComputeZoneInternalOwned, 10, conds...),
		}})
	}
	traits := traitsWithPrompt("Deploy the quarterly report pipeline")
	traits.Headers = http.Header{"X-Task-Type": {"etl"}, "X-Dept": {"Finance-Team"}}
	traits.ToolCount = 4

	// A fresh context per case: a pin lands on its request's state holder and
	// the first one stands, so reusing one context would leak every earlier
	// case's pin into the next.
	pin := func(e *RuleEngine) bool {
		ctx := pricing.WithInputEstimate(ruleCtx(traits), 8000)
		return e.Decide(ctx, "glm-5", 7).Zone == model.ComputeZoneInternalOwned
	}

	require.True(t, pin(mk(model.RuleCondition{Type: model.RuleConditionKeyword, Values: []string{"QUARTERLY"}})), "keyword, case-insensitive")
	assert.False(t, pin(mk(model.RuleCondition{Type: model.RuleConditionKeyword, Values: []string{"refactor"}})))

	require.True(t, pin(mk(model.RuleCondition{Type: model.RuleConditionRegex, Value: "(?i)quarterly report"})), "regex")
	assert.False(t, pin(mk(model.RuleCondition{Type: model.RuleConditionRegex, Value: "^quarterly"})))

	require.True(t, pin(mk(model.RuleCondition{Type: model.RuleConditionHeader, Name: "x-dept", Op: "eq", Value: "finance-team"})), "header eq is case-insensitive on both sides")
	require.True(t, pin(mk(model.RuleCondition{Type: model.RuleConditionHeader, Name: "X-Dept", Op: "contains", Value: "ANCE-"})))
	require.True(t, pin(mk(model.RuleCondition{Type: model.RuleConditionHeader, Name: "X-Dept", Op: "exists"})))
	assert.False(t, pin(mk(model.RuleCondition{Type: model.RuleConditionHeader, Name: "X-Missing", Op: "exists"})), "exists needs the header present")
	assert.False(t, pin(mk(model.RuleCondition{Type: model.RuleConditionHeader, Name: "X-Missing", Op: "eq", Value: "x"})))
	assert.False(t, pin(mk(model.RuleCondition{Type: model.RuleConditionHeader, Name: "X-Dept", Op: "contains", Value: "zzz"})))

	require.True(t, pin(mk(model.RuleCondition{Type: model.RuleConditionTaskTag, Value: " ETL "})), "task tag trims and folds case")
	assert.False(t, pin(mk(model.RuleCondition{Type: model.RuleConditionTaskTag, Value: "train"})))

	require.True(t, pin(mk(model.RuleCondition{Type: model.RuleConditionUser, IDs: []int64{42, 9}})))
	assert.False(t, pin(mk(model.RuleCondition{Type: model.RuleConditionUser, IDs: []int64{42}})))
	require.True(t, pin(mk(model.RuleCondition{Type: model.RuleConditionTeam, IDs: []int64{3}})))
	require.True(t, pin(mk(model.RuleCondition{Type: model.RuleConditionProject, IDs: []int64{5}})))
	assert.False(t, pin(mk(model.RuleCondition{Type: model.RuleConditionTeam, IDs: []int64{99}})))

	lo, hi := int64(1000), int64(10000)
	require.True(t, pin(mk(model.RuleCondition{Type: model.RuleConditionContextLength, Min: &lo, Max: &hi})))
	lo2, hi2 := int64(0), int64(100)
	assert.False(t, pin(mk(model.RuleCondition{Type: model.RuleConditionContextLength, Min: &lo2, Max: &hi2})), "above max")
	lo3 := int64(9000)
	assert.False(t, pin(mk(model.RuleCondition{Type: model.RuleConditionContextLength, Min: &lo3})), "below min")

	lo4, hi4 := int64(2), int64(6)
	require.True(t, pin(mk(model.RuleCondition{Type: model.RuleConditionToolCount, Min: &lo4, Max: &hi4})))
	lo5 := int64(5)
	assert.False(t, pin(mk(model.RuleCondition{Type: model.RuleConditionToolCount, Min: &lo5})))

	// ALL conditions must hold, not any.
	two := mk(model.RuleCondition{Type: model.RuleConditionTaskTag, Value: "etl"},
		model.RuleCondition{Type: model.RuleConditionHeader, Name: "X-Dept", Op: "eq", Value: "ops"})
	assert.False(t, pin(two))
	// An empty condition list matches everything (the deliberate catch-all).
	require.True(t, pin(NewRuleEngine(&fakeRuleRepo{rules: []model.RoutingRule{zoneRule(2, 7, "all", model.ComputeZoneInternalOwned, 10)}})))
}

func TestRuleEngine_ConditionWithoutEstimate(t *testing.T) {
	t.Parallel()
	lo := int64(1)
	e := NewRuleEngine(&fakeRuleRepo{rules: []model.RoutingRule{
		zoneRule(1, 7, "needs-estimate", model.ComputeZoneInternalOwned, 10,
			model.RuleCondition{Type: model.RuleConditionContextLength, Min: &lo}),
	}})
	// No estimate on the context (n = 0) and a positive min: no match.
	d := e.Decide(ruleCtx(traitsWithPrompt("x")), "glm-5", 7)
	assert.Empty(t, d.Zone)
	assert.Empty(t, d.Action)
}

func TestRuleEngine_RewriteModelAndModelFilter(t *testing.T) {
	t.Parallel()
	repo := &fakeRuleRepo{rules: []model.RoutingRule{
		rewriteRule(1, "to-group", "internal-gpt", "gpt-*"),
		zoneRule(2, 7, "pin-all", model.ComputeZoneExternalCloud, 60),
	}}
	e := NewRuleEngine(repo)

	d := e.Decide(ruleCtx(traitsWithPrompt("")), "gpt-4o", 7)
	assert.Equal(t, int64(1), d.RuleID)
	assert.Equal(t, model.RuleActionRewriteModel, d.Action)
	assert.Equal(t, "internal-gpt", d.Target)
	assert.Empty(t, d.Zone, "the rewrite pins nothing")

	// The model filter keeps the rule away from other names: the next rule
	// (the catch-all pin) wins instead.
	d2 := e.Decide(ruleCtx(traitsWithPrompt("")), "glm-5", 7)
	assert.Equal(t, int64(2), d2.RuleID)
	assert.Empty(t, d2.Target)
	assert.Equal(t, model.ComputeZoneExternalCloud, d2.Zone)

	// Empty pattern list = every model.
	all := NewRuleEngine(&fakeRuleRepo{rules: []model.RoutingRule{rewriteRule(3, "all", "x")}})
	assert.Equal(t, "x", all.Decide(ruleCtx(traitsWithPrompt("")), "anything-at-all", 7).Target)
}

func TestRuleEngine_MemoizesPerRequest(t *testing.T) {
	t.Parallel()
	repo := &fakeRuleRepo{rules: []model.RoutingRule{
		zoneRule(1, 7, "pin", model.ComputeZoneInternalOwned, 10),
	}}
	e := NewRuleEngine(repo)
	ctx := ruleCtx(traitsWithPrompt(""))

	d1 := e.Decide(ctx, "glm-5", 7)
	require.NotEmpty(t, d1.Action)
	loads := repo.calls.Load()

	// The engine cache answers the second model/decide without a reload, and
	// the per-request memo answers the SAME model with the recorded decision
	// even after the cache is dropped and the repo serves different rules.
	repo.rules = []model.RoutingRule{zoneRule(99, 7, "other", model.ComputeZoneExternalCloud, 10)}
	e.Invalidate(7)
	d2 := e.Decide(ctx, "glm-5", 7)
	assert.Equal(t, d1, d2, "one request evaluates a model once")
	assert.EqualValues(t, loads, repo.calls.Load(), "no reload behind the memo")

	// A different model in the same request evaluates fresh (against the new
	// rules, the cache having been dropped).
	d3 := e.Decide(ctx, "other-model", 7)
	assert.Equal(t, int64(99), d3.RuleID)
}

func TestRuleEngine_ActiveCacheAndInvalidate(t *testing.T) {
	t.Parallel()
	repo := &fakeRuleRepo{rules: []model.RoutingRule{zoneRule(1, 0, "pin", model.ComputeZoneInternalOwned, 10)}}
	e := NewRuleEngine(repo)

	// org 0 uses the global set; org 7's set embeds it via the repo.
	assert.True(t, e.Active(0))
	assert.True(t, e.Active(7))
	assert.EqualValues(t, 2, repo.calls.Load())
	assert.True(t, e.Active(7), "the cached answer, not a reload")
	assert.EqualValues(t, 2, repo.calls.Load())

	// An org-specific invalidation drops only that org.
	e.Invalidate(7)
	assert.True(t, e.Active(7))
	assert.EqualValues(t, 3, repo.calls.Load())

	// The wildcard drops everything.
	e.Invalidate(-1)
	assert.True(t, e.Active(0))
	assert.True(t, e.Active(7))
	assert.EqualValues(t, 5, repo.calls.Load())

	// No rules: Active is false. A failed load is held for a short while —
	// a stalled database is not re-queried on every request — and an
	// invalidation drops the hold, so recovery can be forced.
	down := &fakeRuleRepo{err: errors.New("db down")}
	e2 := NewRuleEngine(down)
	assert.False(t, e2.Active(7))
	assert.False(t, e2.Active(7))
	assert.EqualValues(t, 1, down.calls.Load(), "the failure is remembered, not re-queried")
	down.rules = []model.RoutingRule{zoneRule(1, 0, "pin", model.ComputeZoneInternalOwned, 10)}
	down.err = nil
	assert.False(t, e2.Active(7), "still inside the failure hold")
	assert.EqualValues(t, 1, down.calls.Load())
	e2.Invalidate(-1)
	assert.True(t, e2.Active(7), "with the hold dropped the rules load")
	assert.EqualValues(t, 2, down.calls.Load())
	// And Decide survives a failure as the zero decision.
	e3 := NewRuleEngine(&fakeRuleRepo{err: errors.New("db down")})
	assert.Equal(t, RoutingDecision{}, e3.Decide(ruleCtx(traitsWithPrompt("x")), "m", 7))
}

// A bound of 0 means "unbounded on this side" at evaluation too, not only in
// the write validation: a form that sends max: 0 asks for "min or more".
func TestRuleEngine_ZeroBoundIsUnbounded(t *testing.T) {
	t.Parallel()
	zero, one := int64(0), int64(1)
	e := NewRuleEngine(&fakeRuleRepo{rules: []model.RoutingRule{
		zoneRule(1, 7, "with tools", model.ComputeZoneInternalOwned, 10,
			model.RuleCondition{Type: model.RuleConditionToolCount, Min: &one, Max: &zero}),
	}})
	traits := traitsWithPrompt("hello")
	traits.ToolCount = 3
	d := e.Decide(ruleCtx(traits), "glm-5", 7)
	assert.EqualValues(t, 1, d.RuleID, "min 1, max 0: any count from one up")
	assert.Equal(t, model.ComputeZoneInternalOwned, d.Zone)

	traits.ToolCount = 0
	d = e.Decide(ruleCtx(traits), "glm-5", 7)
	assert.Zero(t, d.RuleID, "no tools: under the lower bound")
}

func TestRuleEngine_SkipsInvalidStoredRule(t *testing.T) {
	t.Parallel()
	broken := zoneRule(1, 7, "broken", model.ComputeZoneInternalOwned, 10)
	broken.SetConditionList([]model.RuleCondition{{Type: model.RuleConditionRegex, Value: "(unclosed"}})
	good := zoneRule(2, 7, "good", model.ComputeZoneExternalCloud, 20)
	e := NewRuleEngine(&fakeRuleRepo{rules: []model.RoutingRule{broken, good}})

	d := e.Decide(ruleCtx(traitsWithPrompt("")), "glm-5", 7)
	assert.Equal(t, int64(2), d.RuleID, "the rule that fails validation is skipped, not fatal")
}

func TestRuleEngine_Simulate(t *testing.T) {
	t.Parallel()
	keyword := zoneRule(1, 0, "global-keyword", model.ComputeZoneInternalOwned, 10,
		model.RuleCondition{Type: model.RuleConditionKeyword, Values: []string{"sensitive"}})
	rewrite := rewriteRule(2, "org-rewrite", "internal-gpt", "gpt-*")
	rewrite.OrgID = 7
	rewrite.Priority = 20
	catchAll := zoneRule(3, 7, "catch-all", model.ComputeZoneExternalCloud, 30,
		model.RuleCondition{Type: model.RuleConditionHeader, Name: "X-Dept", Op: "eq", Value: "ops"})
	repo := &fakeRuleRepo{rules: []model.RoutingRule{keyword, rewrite, catchAll}}
	e := NewRuleEngine(repo)

	headers := http.Header{"X-Dept": {"finance"}}
	res, err := e.Simulate(context.Background(), SimulateInput{
		OrgID: 7, Model: "gpt-4o", Prompt: "handle sensitive data",
		Headers: headers, UserID: 9, TeamID: 3, ProjectID: 5, InputTokens: 5000, ToolCount: 1,
	})
	require.NoError(t, err)
	require.Len(t, res.Steps, 3)

	assert.Equal(t, "global", res.Steps[0].Scope)
	assert.Equal(t, "org", res.Steps[1].Scope)
	assert.True(t, res.Steps[0].ModelHit && res.Steps[0].Matched, "the keyword hit")
	assert.True(t, res.Steps[1].ModelHit && res.Steps[1].Matched, "the rewrite hit (every rule is reported)")
	assert.False(t, res.Steps[2].Matched)
	assert.Equal(t, []string{`conditions[0] (header)`}, res.Steps[2].Failed)

	assert.Equal(t, int64(1), res.Decision.RuleID, "the first match decides")
	assert.Equal(t, model.RuleActionPinZone, res.Decision.Action)
	assert.Equal(t, model.ComputeZoneInternalOwned, res.Decision.Zone)
	assert.Empty(t, res.Decision.Target)

	// A miss on the model filter names the filter, and the rewrite decision
	// carries its target with the pin still reported.
	res2, err := e.Simulate(context.Background(), SimulateInput{OrgID: 7, Model: "glm-5", Prompt: "sensitive"})
	require.NoError(t, err)
	assert.False(t, res2.Steps[1].ModelHit)
	assert.Equal(t, []string{"model_patterns"}, res2.Steps[1].Failed)
	assert.Equal(t, int64(1), res2.Decision.RuleID)
	assert.Equal(t, model.ComputeZoneInternalOwned, res2.Decision.Zone)

	res3, err := e.Simulate(context.Background(), SimulateInput{OrgID: 7, Model: "gpt-4o", Headers: http.Header{"X-Dept": {"ops"}}})
	require.NoError(t, err)
	assert.True(t, res3.Steps[2].Matched)
	assert.Equal(t, int64(2), res3.Decision.RuleID, "the keyword missed (no prompt), the rewrite decides")
	assert.Equal(t, "internal-gpt", res3.Decision.Target)

	// The caller's context state is untouched: simulation pins only its own
	// holder.
	ctx := ruleCtx(traitsWithPrompt("sensitive"))
	_, err = e.Simulate(ctx, SimulateInput{OrgID: 7, Model: "m", Prompt: "sensitive"})
	require.NoError(t, err)
	zone, id, name := ZonePinFrom(ctx)
	assert.Empty(t, zone)
	assert.Zero(t, id)
	assert.Empty(t, name)

	// A repo failure surfaces to the admin caller.
	e2 := NewRuleEngine(&fakeRuleRepo{err: errors.New("db down")})
	_, err = e2.Simulate(context.Background(), SimulateInput{OrgID: 7})
	require.Error(t, err)
}

// zoneProviderMapping builds one mapping on a provider labelled with the
// given compute zone.
func zoneProviderMapping(id int64, providerName, zone string, weight int) (model.Provider, model.ProviderModel) {
	p := model.Provider{ID: id, Name: providerName, Status: 1, APIKey: "key-" + providerName, ComputeZone: zone}
	m := model.ProviderModel{
		ID: id, ProviderID: id, ModelName: "glm-5", ProviderModel: "glm-5-upstream",
		Weight: weight, Priority: 1, Status: 1, RoutingStrategy: "weighted_random",
		Provider: p, ExtraConfig: datatypes.JSON("{}"),
	}
	return p, m
}

// newZoneResolver wires a resolver whose repo serves the two zone-labelled
// mappings, with the rule engine attached.
func newZoneResolver(t *testing.T, repo *mockProviderModelRepo, engine *RuleEngine) *Resolver {
	t.Helper()
	reg := provider.NewRegistry()
	reg.Register("internal", &mockProvider{name: "internal"})
	reg.Register("cloud", &mockProvider{name: "cloud"})
	r := NewResolver(reg, repo, provider.NewHealthTracker(),
		map[StrategyName]RoutingStrategy{StrategyWeightedRandom: &WeightedRandomStrategy{}}, nil, nil, nil, nil)
	r.SetRuleEngine(engine)
	return r
}

func TestResolver_ZonePinFiltersCachedAndUncached(t *testing.T) {
	t.Parallel()
	_, internal := zoneProviderMapping(1, "internal", model.ComputeZoneInternalOwned, 10)
	_, cloud := zoneProviderMapping(2, "cloud", model.ComputeZoneExternalCloud, 10)
	repo := &mockProviderModelRepo{data: map[string][]model.ProviderModel{"glm-5": {internal, cloud}}}
	rules := &fakeRuleRepo{rules: []model.RoutingRule{
		zoneRule(1, 7, "keep-internal", model.ComputeZoneInternalOwned, 10),
	}}
	r := newZoneResolver(t, repo, NewRuleEngine(rules))
	ctx := ruleCtx(traitsWithPrompt(""))

	// Uncached path: only the zone's channel survives, stamped.
	routes, err := r.Resolve(ctx, "glm-5", 7)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	assert.Equal(t, "internal", routes[0].Provider.Name())
	assert.Equal(t, model.ComputeZoneInternalOwned, routes[0].RoutingZone)
	assert.Equal(t, int64(1), routes[0].RoutingRuleID)
	assert.Equal(t, "keep-internal", routes[0].RoutingRuleName)

	// Cached path: same funnel, same stamp.
	routes2, err := r.Resolve(ctx, "glm-5", 7)
	require.NoError(t, err)
	require.Len(t, routes2, 1)
	assert.Equal(t, model.ComputeZoneInternalOwned, routes2[0].RoutingZone)
	assert.NotSame(t, routes[0], routes2[0], "the cached path hands out copies too")

	// The shared cache itself is untouched by the stamping: a fresh request
	// (its own pin to the same zone) reads unstamped entries and gets its
	// own copies.
	r.Invalidate()
	bystander := ruleCtx(traitsWithPrompt("bystander"))
	bRoutes, err := r.Resolve(bystander, "glm-5", 7)
	require.NoError(t, err)
	require.Len(t, bRoutes, 1)
	assert.Equal(t, model.ComputeZoneInternalOwned, bRoutes[0].RoutingZone)

	// Without traits (a playground-like request) rules do not run: both
	// channels, no stamp.
	r.Invalidate()
	freeRoutes, err := r.Resolve(context.Background(), "glm-5", 7)
	require.NoError(t, err)
	require.Len(t, freeRoutes, 2)
	assert.Empty(t, freeRoutes[0].RoutingZone)
	assert.Zero(t, freeRoutes[0].RoutingRuleID)
}

func TestResolver_ZonePinUnavailableAndFree(t *testing.T) {
	t.Parallel()
	_, cloudOnly := zoneProviderMapping(2, "cloud", model.ComputeZoneExternalCloud, 10)
	repo := &mockProviderModelRepo{data: map[string][]model.ProviderModel{"glm-5": {cloudOnly}}}
	rules := &fakeRuleRepo{rules: []model.RoutingRule{
		zoneRule(1, 7, "keep-internal", model.ComputeZoneInternalOwned, 10),
	}}
	r := newZoneResolver(t, repo, NewRuleEngine(rules))
	ctx := ruleCtx(traitsWithPrompt(""))

	// Pinned to internal, only a cloud channel exists: refused, not leaked.
	_, err := r.Resolve(ctx, "glm-5", 7)
	require.ErrorIs(t, err, ErrZoneUnavailable)
	assert.Contains(t, err.Error(), `no channel labelled "internal_owned"`)
	assert.Contains(t, err.Error(), "keep-internal")

	// The uncached probe path fails closed the same way (the cache never
	// stores the failure).
	_, err = r.Resolve(ctx, "glm-5", 7)
	require.ErrorIs(t, err, ErrZoneUnavailable)

	// No rules for this request (no traits): both the free resolve works.
	freeRoutes, err := r.Resolve(context.Background(), "glm-5", 7)
	require.NoError(t, err)
	require.Len(t, freeRoutes, 1)
}

// The ledger's rule trace under a guardrail pin. A pin_zone rule the guardrail
// overrode did not shape the request — its zone was ignored — so the guardrail
// is credited; a rewrite rule still did (the model was rewritten) and keeps the
// credit, with the guardrail's zone.
func TestResolver_TraceUnderGuardrailPin(t *testing.T) {
	t.Parallel()
	_, internal := zoneProviderMapping(1, "internal", model.ComputeZoneInternalOwned, 10)
	_, cloud := zoneProviderMapping(2, "cloud", model.ComputeZoneExternalCloud, 10)
	repo := &mockProviderModelRepo{data: map[string][]model.ProviderModel{
		"glm-5":    {internal, cloud},
		"glm-fast": {cloud, internal},
	}}
	pinCtx := ruleCtx(traitsWithPrompt(""))
	ContextWithZonePin(pinCtx, model.ComputeZoneInternalOwned, 0, "guardrail:sensitive")

	overridden := newZoneResolver(t, repo, NewRuleEngine(&fakeRuleRepo{rules: []model.RoutingRule{
		zoneRule(3, 7, "default-external", model.ComputeZoneExternalCloud, 10),
	}}))
	routes, err := overridden.Resolve(pinCtx, "glm-5", 7)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	assert.Equal(t, "internal", routes[0].Provider.Name(), "the guardrail's pin stands")
	assert.Equal(t, model.ComputeZoneInternalOwned, routes[0].RoutingZone)
	assert.Zero(t, routes[0].RoutingRuleID, "an overridden pin rule is not credited")
	assert.Equal(t, "guardrail:sensitive", routes[0].RoutingRuleName)

	// A fresh request: the first one memoized its decision (per request).
	pinCtx2 := ruleCtx(traitsWithPrompt(""))
	ContextWithZonePin(pinCtx2, model.ComputeZoneInternalOwned, 0, "guardrail:sensitive")
	rewritten := newZoneResolver(t, repo, NewRuleEngine(&fakeRuleRepo{rules: []model.RoutingRule{
		rewriteRule(4, "summary-fast", "glm-fast", "glm-*"),
	}}))
	routes, err = rewritten.Resolve(pinCtx2, "glm-5", 7)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	assert.Equal(t, "internal", routes[0].Provider.Name(), "the rewrite target's internal channel only")
	assert.Equal(t, int64(4), routes[0].RoutingRuleID, "a rewrite still shapes the request and is credited")
	assert.Equal(t, "summary-fast", routes[0].RoutingRuleName)
	assert.Equal(t, model.ComputeZoneInternalOwned, routes[0].RoutingZone)
}

func TestResolver_RewriteResolvesTarget(t *testing.T) {
	t.Parallel()
	_, cloud := zoneProviderMapping(2, "cloud", model.ComputeZoneExternalCloud, 10)
	repo := &mockProviderModelRepo{data: map[string][]model.ProviderModel{
		"glm-5": {cloud},
		"internal-gpt": {func() model.ProviderModel {
			_, m := zoneProviderMapping(1, "internal", model.ComputeZoneInternalOwned, 10)
			return m
		}()},
	}}
	rules := &fakeRuleRepo{rules: []model.RoutingRule{
		rewriteRule(1, "to-internal", "internal-gpt", "gpt-*"),
	}}
	r := newZoneResolver(t, repo, NewRuleEngine(rules))

	// The rewrite resolves the TARGET's routes, still stamped with the
	// rewrite rule (no pin anywhere).
	routes, err := r.Resolve(ruleCtx(traitsWithPrompt("")), "gpt-4o", 7)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	assert.Equal(t, "internal", routes[0].Provider.Name())
	assert.Zero(t, routes[0].RoutingZone)
	assert.Equal(t, int64(1), routes[0].RoutingRuleID)
	assert.Equal(t, "to-internal", routes[0].RoutingRuleName)

	// A pin already on the request (a guardrail reroute, which lands before
	// any rule) filters the REWRITE TARGET's routes too: the target has only
	// an internal channel, so a pin to external refuses the request.
	pinCtx := ruleCtx(traitsWithPrompt(""))
	ContextWithZonePin(pinCtx, model.ComputeZoneExternalCloud, 0, "guardrail:data-class")
	r2 := newZoneResolver(t, repo, NewRuleEngine(&fakeRuleRepo{rules: []model.RoutingRule{
		rewriteRule(1, "to-internal", "internal-gpt", "gpt-*"),
	}}))
	_, err = r2.Resolve(pinCtx, "gpt-4o", 7)
	require.ErrorIs(t, err, ErrZoneUnavailable)
	assert.Contains(t, err.Error(), "guardrail:data-class")
}

func TestResolver_AliasRoutesPassThroughZonePin(t *testing.T) {
	t.Parallel()
	_, cloud := zoneProviderMapping(2, "cloud", model.ComputeZoneExternalCloud, 10)
	repo := &mockProviderModelRepo{data: map[string][]model.ProviderModel{"glm-5": {cloud}}}
	rules := &fakeRuleRepo{rules: []model.RoutingRule{
		zoneRule(1, 7, "keep-internal", model.ComputeZoneInternalOwned, 10),
	}}
	r := newZoneResolver(t, repo, NewRuleEngine(rules))
	r.aliasResolver = &fakeAliasResolver{routes: func() []*RouteResult {
		return []*RouteResult{candidateToRouteResult(RouteCandidate{
			Provider:    mustRegistryProvider(t, r, "cloud"),
			ProviderRow: &cloud.Provider,
		})}
	}}

	// An alias hit must cross the same zone filter as a plain model.
	_, err := r.Resolve(ruleCtx(traitsWithPrompt("")), "team-alias", 7)
	require.ErrorIs(t, err, ErrZoneUnavailable)
}

func mustRegistryProvider(t *testing.T, r *Resolver, name string) provider.Provider {
	t.Helper()
	p, ok := r.Registry().Get(name)
	require.True(t, ok)
	return p
}

type fakeAliasResolver struct {
	routes func() []*RouteResult
}

func (f *fakeAliasResolver) ResolveAlias(context.Context, string, int64) ([]*RouteResult, error, bool) {
	return f.routes(), nil, true
}

func (f *fakeAliasResolver) AliasMeta(context.Context, string, int64) (AliasMeta, bool) {
	return AliasMeta{}, false
}

func TestResolver_RuleEngineLoadFailureDoesNotBreakResolve(t *testing.T) {
	t.Parallel()
	_, cloud := zoneProviderMapping(2, "cloud", model.ComputeZoneExternalCloud, 10)
	repo := &mockProviderModelRepo{data: map[string][]model.ProviderModel{"glm-5": {cloud}}}
	r := newZoneResolver(t, repo, NewRuleEngine(&fakeRuleRepo{err: errors.New("db down")}))

	routes, err := r.Resolve(ruleCtx(traitsWithPrompt("")), "glm-5", 7)
	require.NoError(t, err, "routing rules must never fail a request on their own")
	require.Len(t, routes, 1)
	assert.Empty(t, routes[0].RoutingZone)
}

func TestRuleEngine_ConcurrentFirstUse(t *testing.T) {
	t.Parallel()
	repo := &fakeRuleRepo{rules: []model.RoutingRule{
		zoneRule(1, 7, "pin", model.ComputeZoneInternalOwned, 10),
	}}
	e := NewRuleEngine(repo)
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			assert.True(t, e.Active(7))
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	assert.EqualValues(t, 1, repo.calls.Load(), "one flight collapses the concurrent cold loads")
}
