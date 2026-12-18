package router

import (
	"context"
	"errors"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// answer is one queued classifier reply.
type answer struct {
	res LabelResult
	err error
}

func ok(res LabelResult) answer { return answer{res: res} }

// fakeLabeler answers from a queue (one reply per call, the last one repeats)
// and records its calls, so tests can tell one classification per request
// from one per Decide. A probe is answered only when probes is set.
type fakeLabeler struct {
	active bool
	probes bool
	asks   []LabelRequest
	queue  []answer
}

func (f *fakeLabeler) Active(int64) bool { return f.active }

func (f *fakeLabeler) Labels(_ context.Context, _ int64, req LabelRequest) (LabelResult, error) {
	if req.Probe && !f.probes {
		return LabelResult{}, nil
	}
	f.asks = append(f.asks, req)
	if len(f.queue) == 0 {
		return LabelResult{}, nil
	}
	one := f.queue[0]
	if len(f.queue) > 1 {
		f.queue = f.queue[1:]
	}
	return one.res, one.err
}

func (f *fakeLabeler) calls() int { return len(f.asks) }

func labelRule(id int64, name, label, zone string, priority int, values ...string) model.RoutingRule {
	return zoneRule(id, 7, name, zone, priority, model.RuleCondition{Type: model.RuleConditionLabel, Name: label, Values: values})
}

func codingResult(mode string) LabelResult {
	return LabelResult{
		ClassifierID: 3, ClassifierName: "task-clf", Mode: mode, Version: "v1",
		Labels: map[string]string{"task_type": "Coding"}, Confidence: map[string]float64{"task_type": 0.93},
	}
}

func labeling(rules []model.RoutingRule, active bool, queue ...answer) (*RuleEngine, *fakeLabeler) {
	e := NewRuleEngine(&fakeRuleRepo{rules: rules})
	l := &fakeLabeler{active: active, probes: true, queue: queue}
	e.SetLabeler(l)
	return e, l
}

// labelRules is the rule set of the label tests: a label rule on top, a
// catch-all under it.
var labelRules = []model.RoutingRule{
	labelRule(1, "coding-internal", "task_type", model.ComputeZoneInternalOwned, 10, "coding", "debugging"),
	zoneRule(2, 7, "catch-all", model.ComputeZoneExternalCloud, 20),
}

// With no labeler a label condition holds for no request, and nothing is
// classified: a deployment without classifiers runs exactly as before.
func TestRuleEngine_NoLabeler(t *testing.T) {
	t.Parallel()
	e := NewRuleEngine(&fakeRuleRepo{rules: labelRules})
	require.True(t, e.Active(7), "a rule is active even when its label can never be read")

	ctx := ruleCtx(traitsWithPrompt("refactor this function"))
	d := e.Decide(ctx, "glm-5", 7)
	assert.Equal(t, int64(2), d.RuleID, "the label rule does not match; the catch-all does")
	assert.Equal(t, model.ComputeZoneExternalCloud, d.Zone)

	// The empty org: Active is false, the traits middleware reads no body.
	assert.False(t, NewRuleEngine(&fakeRuleRepo{}).Active(7))
}

// An enforcing classifier's labels decide: the label condition matches on the
// label's value, case-insensitively, and fails otherwise.
func TestRuleEngine_EnforcingLabelsDecide(t *testing.T) {
	t.Parallel()
	e, labeler := labeling(labelRules, true, ok(codingResult(model.ClassifierModeEnforce)))

	ctx := ruleCtx(traitsWithPrompt("refactor this function"))
	d := e.Decide(ctx, "glm-5", 7)
	assert.Equal(t, int64(1), d.RuleID)
	assert.Equal(t, model.ComputeZoneInternalOwned, d.Zone)
	require.Len(t, labeler.asks, 1)
	ask := labeler.asks[0]
	assert.Equal(t, "glm-5", ask.Model)
	assert.Equal(t, "refactor this function", ask.Prompt)
	assert.False(t, ask.Probe, "the request path is no probe")

	// The same request resolves three more times (handler, gateway service,
	// fallback): one classification, one decision per model.
	for i := 0; i < 3; i++ {
		assert.Equal(t, d, e.Decide(ctx, "glm-5", 7))
	}
	assert.Equal(t, int64(1), e.Decide(ctx, "glm-5-air", 7).RuleID, "the fallback's model reads the same labels")
	assert.Equal(t, 1, labeler.calls(), "one request, one classification — whatever models its resolves name")

	// A label the condition does not list, and a low-confidence label that
	// is absent altogether: neither matches, the catch-all decides.
	other, _ := labeling(labelRules, true, ok(LabelResult{ClassifierID: 3, Mode: model.ClassifierModeEnforce, Labels: map[string]string{"task_type": "translation"}}))
	assert.Equal(t, int64(2), other.Decide(ruleCtx(traitsWithPrompt("translate this")), "glm-5", 7).RuleID)

	none, _ := labeling(labelRules, true, ok(LabelResult{ClassifierID: 3, Mode: model.ClassifierModeEnforce, LowConfidence: []string{"task_type"}}))
	assert.Equal(t, int64(2), none.Decide(ruleCtx(traitsWithPrompt("...")), "glm-5", 7).RuleID, "a low-confidence label is absent, so it matches nothing")
}

// A shadow classifier records without deciding: the label conditions fail on
// the request path, the catch-all decides, and the trace names the rule the
// shadow WOULD have let match.
func TestRuleEngine_ShadowRecordsWouldMatch(t *testing.T) {
	t.Parallel()
	e, _ := labeling(labelRules, true, ok(codingResult(model.ClassifierModeShadow)))

	var traces []LabelTrace
	ctx := ContextWithLabelSink(ruleCtx(traitsWithPrompt("refactor this function")), func(tr LabelTrace) { traces = append(traces, tr) })
	d := e.Decide(ctx, "glm-5", 7)
	assert.Equal(t, int64(2), d.RuleID, "a shadow label decides nothing")
	assert.Equal(t, model.ComputeZoneExternalCloud, d.Zone)
	require.Len(t, traces, 1, "one trace per request, however many resolves follow")
	tr := traces[0]
	assert.Equal(t, int64(3), tr.ClassifierID)
	assert.Equal(t, "task-clf", tr.ClassifierName)
	assert.Equal(t, model.ClassifierModeShadow, tr.Mode)
	assert.Equal(t, "v1", tr.Version)
	assert.Equal(t, "Coding", tr.Labels["task_type"])
	assert.InDelta(t, 0.93, tr.Confidence["task_type"], 1e-9)
	assert.Empty(t, tr.Error)
	require.NotNil(t, tr.WouldMatch)
	assert.Equal(t, int64(1), tr.WouldMatch.RuleID)
	assert.Equal(t, "coding-internal", tr.WouldMatch.RuleName)
	assert.Equal(t, model.RuleActionPinZone, tr.WouldMatch.ActionType)
	assert.Equal(t, model.ComputeZoneInternalOwned, tr.WouldMatch.ActionValue)
	assert.Equal(t, int64(2), tr.WouldMatch.DecidedRuleID, "the rule that actually decided")

	// Three more resolves, one of another model: still one trace.
	e.Decide(ctx, "glm-5", 7)
	e.Decide(ctx, "glm-5", 7)
	e.Decide(ctx, "glm-5-air", 7)
	require.Len(t, traces, 1)

	// A shadow answer no label rule wants: no would-match.
	miss, _ := labeling(labelRules, true, ok(LabelResult{ClassifierID: 3, Mode: model.ClassifierModeShadow, Labels: map[string]string{"task_type": "chat"}}))
	got := collectTrace(miss, "hi")
	require.NotNil(t, got)
	assert.Nil(t, got.WouldMatch)

	// A label rule for another model is no candidate.
	pattern := labelRule(9, "other-model-only", "task_type", model.ComputeZoneInternalOwned, 5, "coding")
	pattern.SetPatternList([]string{"other-*"})
	other, _ := labeling([]model.RoutingRule{pattern, labelRules[1]}, true, ok(codingResult(model.ClassifierModeShadow)))
	got = collectTrace(other, "refactor")
	require.NotNil(t, got)
	assert.Nil(t, got.WouldMatch)
}

// collectTrace runs one labelled decision and returns the trace the sink saw
// (nil = none).
func collectTrace(e *RuleEngine, prompt string) *LabelTrace {
	var got *LabelTrace
	ctx := ContextWithLabelSink(ruleCtx(traitsWithPrompt(prompt)), func(tr LabelTrace) { copied := tr; got = &copied })
	e.Decide(ctx, "glm-5", 7)
	return got
}

// A classifier that does not answer costs its label conditions the labels —
// they fail, the other rules decide, the request is never failed — and the
// trace records why.
func TestRuleEngine_ClassifierFailureFailsOpen(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{model.ClassifierModeEnforce, model.ClassifierModeShadow} {
		e, labeler := labeling(labelRules, true, answer{
			res: LabelResult{ClassifierID: 5, ClassifierName: "down", Mode: mode}, err: errors.New("the classifier did not answer within 500 ms"),
		})
		var traces []LabelTrace
		ctx := ContextWithLabelSink(ruleCtx(traitsWithPrompt("refactor")), func(tr LabelTrace) { traces = append(traces, tr) })
		d := e.Decide(ctx, "glm-5", 7)
		assert.Equal(t, int64(2), d.RuleID, "%s: the catch-all decides", mode)
		require.Len(t, traces, 1, mode)
		assert.Equal(t, "the classifier did not answer within 500 ms", traces[0].Error)
		assert.Nil(t, traces[0].WouldMatch)

		// A failing classifier is not asked again in the same request.
		e.Decide(ctx, "glm-5", 7)
		e.Decide(ctx, "glm-5-air", 7)
		assert.Equal(t, 1, labeler.calls(), mode)
		require.Len(t, traces, 1, mode)
	}

	// Nothing to record (no classifier covers the model, not sampled, no
	// text): no trace at all, and the labeler is asked once per request.
	e, labeler := labeling(labelRules, true)
	assert.Nil(t, collectTrace(e, ""), "one request, no trace")
	assert.Equal(t, 1, labeler.calls())
}

// A classifier alone (no rule reads a label yet) makes the org active, so the
// traits middleware reads the body and a sampling shadow classifier gathers
// its evidence.
func TestRuleEngine_ClassifierAloneIsActive(t *testing.T) {
	t.Parallel()
	assert.False(t, NewRuleEngine(&fakeRuleRepo{}).Active(7))
	off := NewRuleEngine(&fakeRuleRepo{})
	off.SetLabeler(&fakeLabeler{active: false})
	assert.False(t, off.Active(7))

	e, labeler := labeling(nil, true, ok(LabelResult{ClassifierID: 3, Mode: model.ClassifierModeShadow, Labels: map[string]string{"task_type": "coding"}}))
	require.True(t, e.Active(7))
	tr := collectTrace(e, "fix the test")
	require.NotNil(t, tr)
	assert.Nil(t, tr.WouldMatch, "no rule, nothing to would-match")
	assert.Equal(t, "fix the test", labeler.asks[0].Prompt)
	assert.Equal(t, RoutingDecision{}, e.Decide(ruleCtx(traitsWithPrompt("fix the test")), "glm-5", 7))

	// The labeler inactive for the org: asked nothing, though one is wired.
	quiet, asked := labeling(nil, false, ok(codingResult(model.ClassifierModeEnforce)))
	assert.False(t, quiet.Active(7))
	assert.Nil(t, collectTrace(quiet, "fix"))
	assert.Zero(t, asked.calls())
}

// The simulator's probe asks whatever the sampling would keep, reports the
// labels and the shadow's would-match per rule, and touches no live request.
func TestRuleEngine_SimulateLabels(t *testing.T) {
	t.Parallel()
	e, labeler := labeling(labelRules, true, ok(codingResult(model.ClassifierModeShadow)))

	res, err := e.Simulate(context.Background(), SimulateInput{OrgID: 7, Model: "glm-5", Prompt: "refactor this", InputTokens: 40})
	require.NoError(t, err)
	require.Len(t, res.Steps, 2)
	require.NotNil(t, res.Labels)
	assert.Equal(t, "Coding", res.Labels.Labels["task_type"])
	assert.Empty(t, res.LabelError)
	assert.False(t, res.Steps[0].Matched, "shadow decides nothing, in the simulator as on the request path")
	assert.True(t, res.Steps[0].WouldMatch)
	assert.Equal(t, []string{"conditions[0] (label)"}, res.Steps[0].Failed)
	assert.True(t, res.Steps[1].Matched)
	assert.False(t, res.Steps[1].WouldMatch, "a rule without a label condition is no shadow candidate")
	require.Len(t, labeler.asks, 1)
	assert.True(t, labeler.asks[0].Probe)
	assert.Equal(t, 40, labeler.asks[0].ContextLength)

	// Enforcing: the label rule matches for real.
	enforce, _ := labeling(labelRules, true, ok(codingResult(model.ClassifierModeEnforce)))
	res, err = enforce.Simulate(context.Background(), SimulateInput{OrgID: 7, Model: "glm-5", Prompt: "refactor this"})
	require.NoError(t, err)
	assert.True(t, res.Steps[0].Matched)
	assert.False(t, res.Steps[0].WouldMatch)
	assert.Equal(t, int64(1), res.Decision.RuleID)

	// A classifier that fails: reported beside the verdict, which stands.
	down, _ := labeling(labelRules, true, answer{res: LabelResult{ClassifierID: 3, Mode: model.ClassifierModeEnforce}, err: errors.New("unreachable")})
	res, err = down.Simulate(context.Background(), SimulateInput{OrgID: 7, Model: "glm-5", Prompt: "refactor this"})
	require.NoError(t, err)
	assert.Equal(t, "unreachable", res.LabelError)
	assert.False(t, res.Steps[0].Matched)
	assert.True(t, res.Steps[1].Matched)

	// No labeler, or a labeler that answers no probe (no classifier covers
	// the org): no labels, the verdict as before.
	plain, err := NewRuleEngine(&fakeRuleRepo{rules: labelRules}).Simulate(context.Background(), SimulateInput{OrgID: 7, Model: "glm-5", Prompt: "x"})
	require.NoError(t, err)
	assert.Nil(t, plain.Labels)
	assert.True(t, plain.Steps[1].Matched)
	none := NewRuleEngine(&fakeRuleRepo{rules: labelRules})
	none.SetLabeler(&fakeLabeler{active: true, queue: []answer{ok(codingResult(model.ClassifierModeEnforce))}})
	plain, err = none.Simulate(context.Background(), SimulateInput{OrgID: 7, Model: "glm-5", Prompt: "x"})
	require.NoError(t, err)
	assert.Nil(t, plain.Labels)
	assert.True(t, plain.Steps[1].Matched)
	// The live path of the same engine is classified: the probe is what the
	// labeler declined.
	require.NotNil(t, collectTrace(none, "x"))
}

func TestLabelConditionValidation(t *testing.T) {
	t.Parallel()
	cond := func(c model.RuleCondition) error {
		rule := zoneRule(1, 7, "r", model.ComputeZoneInternalOwned, 10, c)
		return model.ValidateRoutingRule(&rule)
	}
	require.NoError(t, cond(model.RuleCondition{Type: model.RuleConditionLabel, Name: "task_type", Values: []string{"coding", "Chat"}}))
	assert.Contains(t, cond(model.RuleCondition{Type: model.RuleConditionLabel, Values: []string{"coding"}}).Error(), "conditions[0] (label): name")
	assert.Contains(t, cond(model.RuleCondition{Type: model.RuleConditionLabel, Name: "Task Type", Values: []string{"coding"}}).Error(), "conditions[0] (label): name")
	assert.Contains(t, cond(model.RuleCondition{Type: model.RuleConditionLabel, Name: "task_type"}).Error(), "at least one value")
	assert.Contains(t, cond(model.RuleCondition{Type: model.RuleConditionLabel, Name: "task_type", Values: []string{" "}}).Error(), "must not be empty")
	assert.Contains(t, cond(model.RuleCondition{Type: model.RuleConditionLabel, Name: "task_type", Values: []string{string(make([]byte, 300))}}).Error(), "at most 256 characters")
}
