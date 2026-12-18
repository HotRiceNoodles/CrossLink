package model

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validRoutingRule() *RoutingRule {
	r := &RoutingRule{
		OrgID:       7,
		Name:        "keep-internal",
		Status:      1,
		Priority:    10,
		ActionType:  RuleActionPinZone,
		ActionValue: ComputeZoneInternalOwned,
	}
	r.SetPatternList([]string{"glm-*", "internal-*"})
	r.SetConditionList([]RuleCondition{
		{Type: RuleConditionKeyword, Values: []string{"季度报表"}},
		{Type: RuleConditionHeader, Name: "X-Task-Type", Op: "eq", Value: "etl"},
	})
	return r
}

func TestValidateRoutingRule_AcceptsValidRule(t *testing.T) {
	r := validRoutingRule()
	require.NoError(t, ValidateRoutingRule(r))

	// A rewrite rule with no conditions (the catch-all a pipeline parks last).
	rw := &RoutingRule{Name: "all", Status: 1, ActionType: RuleActionRewriteModel, ActionValue: "glm-5"}
	rw.SetConditionList(nil)
	require.NoError(t, ValidateRoutingRule(rw))

	// The header op defaults to eq, so an omitted op with a value is valid.
	hdr := validRoutingRule()
	hdr.SetConditionList([]RuleCondition{{Type: RuleConditionHeader, Name: "X-Dept", Value: "hr"}})
	require.NoError(t, ValidateRoutingRule(hdr))
}

func TestValidateRoutingRule_FieldBounds(t *testing.T) {
	r := validRoutingRule()

	r.Name = ""
	assert.EqualError(t, ValidateRoutingRule(r), "name is required")
	r.Name = strings.Repeat("名", MaxRuleNameRunes+1)
	assert.Contains(t, ValidateRoutingRule(r).Error(), "name must be at most")

	r = validRoutingRule()
	r.Description = strings.Repeat("d", MaxRuleDescRunes+1)
	assert.Contains(t, ValidateRoutingRule(r).Error(), "description must be at most")

	r = validRoutingRule()
	r.Status = 2
	assert.Contains(t, ValidateRoutingRule(r).Error(), "status must be 0")

	r = validRoutingRule()
	r.OrgID = -1
	assert.Contains(t, ValidateRoutingRule(r).Error(), "org_id must not be negative")
}

func TestValidateRoutingRule_ActionRules(t *testing.T) {
	r := validRoutingRule()
	r.ActionType = "teleport"
	assert.Contains(t, ValidateRoutingRule(r).Error(), "action_type must be")

	r.ActionType = RuleActionPinZone
	r.ActionValue = "somewhere-else"
	assert.Contains(t, ValidateRoutingRule(r).Error(), "action_value must be internal_owned or external_cloud")

	r.ActionValue = ""
	assert.Contains(t, ValidateRoutingRule(r).Error(), "action_value must be internal_owned or external_cloud")

	r.ActionType = RuleActionRewriteModel
	r.ActionValue = "  "
	assert.Contains(t, ValidateRoutingRule(r).Error(), "action_value must name the target model")
}

func TestValidateRoutingRule_ModelPatterns(t *testing.T) {
	r := validRoutingRule()
	r.SetPatternList([]string{"ok", "  "})
	assert.Contains(t, ValidateRoutingRule(r).Error(), "model_patterns[1]: every pattern must be a non-empty string")

	r.SetPatternList([]string{strings.Repeat("m", MaxRulePatternRunes+1)})
	assert.Contains(t, ValidateRoutingRule(r).Error(), "model_patterns[0]: pattern must be at most")

	many := make([]string, MaxRulePatterns+1)
	for i := range many {
		many[i] = "m"
	}
	r.SetPatternList(many)
	assert.Contains(t, ValidateRoutingRule(r).Error(), "model_patterns must hold at most")
}

func TestValidateRoutingRule_ConditionRules(t *testing.T) {
	mk := func(conds ...RuleCondition) *RoutingRule {
		r := validRoutingRule()
		r.SetConditionList(conds)
		return r
	}

	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: "astrology"})).Error(), "unknown condition type")

	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionKeyword})).Error(),
		"conditions[0] (keyword): at least one value is required")
	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionKeyword, Values: []string{strings.Repeat("k", MaxRuleValueRunes+1)}})).Error(),
		"values[0] must be at most")

	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionRegex})).Error(), "a pattern is required")
	err := ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionRegex, Value: "(unclosed"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "conditions[0] (regex): invalid pattern:")
	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionRegex, Value: strings.Repeat("a", MaxRuleRegexBytes+1)})).Error(),
		"pattern must be at most 512 bytes")
	// Case-insensitivity is the author's job via (?i); it still compiles.
	require.NoError(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionRegex, Value: "(?i)quarterly"})))

	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionHeader, Name: "bad header", Op: "eq", Value: "v"})).Error(),
		"name must be a valid HTTP header name")
	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionHeader, Name: "X-Ok", Op: "eq"})).Error(),
		"value is required for eq")
	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionHeader, Name: "X-Ok", Op: "contains"})).Error(),
		"value is required for contains")
	assert.NoError(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionHeader, Name: "X-Ok", Op: "exists", Value: "ignored"})),
		"exists needs no value")
	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionHeader, Name: "X-Ok", Op: "matches"})).Error(),
		"op must be eq, contains or exists")
	// A separator character is not a token character.
	assert.Error(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionHeader, Name: "X;Bad", Op: "exists"})))

	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionTaskTag})).Error(), "(task_tag): value is required")

	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionTeam})).Error(), "(team): at least one id is required")
	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionUser, IDs: []int64{1, 0}})).Error(), "ids must be positive")
	manyIDs := make([]int64, MaxRuleIDs+1)
	for i := range manyIDs {
		manyIDs[i] = 1
	}
	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionProject, IDs: manyIDs})).Error(), "at most 200 ids")

	lo, hi := int64(10), int64(5)
	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionContextLength, Min: &lo, Max: &hi})).Error(),
		"(context_length): min must not exceed max")
	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionToolCount})).Error(),
		"(tool_count): a min or max greater than 0 is required")
	neg := int64(-1)
	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionToolCount, Min: &neg})).Error(),
		"(tool_count): min must not be negative")
	// Zero is "unbounded on this side": a legal edge, but a condition bounded
	// by zero on both sides bounds nothing.
	zero := int64(0)
	one := int64(1)
	require.NoError(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionContextLength, Min: &zero, Max: &hi})))
	require.NoError(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionToolCount, Min: &one, Max: &zero})))
	assert.Contains(t, ValidateRoutingRule(mk(RuleCondition{Type: RuleConditionToolCount, Min: &zero, Max: &zero})).Error(),
		"a min or max greater than 0 is required")

	tooMany := make([]RuleCondition, MaxRuleConditions+1)
	for i := range tooMany {
		tooMany[i] = RuleCondition{Type: RuleConditionTaskTag, Value: "etl"}
	}
	assert.Contains(t, ValidateRoutingRule(mk(tooMany...)).Error(), "conditions must hold at most 16 conditions")

	// The message points at the offending index, not the first.
	badIdx := mk(
		RuleCondition{Type: RuleConditionTaskTag, Value: "etl"},
		RuleCondition{Type: RuleConditionRegex, Value: "(bad"},
	)
	assert.Contains(t, ValidateRoutingRule(badIdx).Error(), "conditions[1] (regex)")
}

func TestRoutingRule_JSONAccessors(t *testing.T) {
	r := validRoutingRule()
	assert.Equal(t, []string{"glm-*", "internal-*"}, r.PatternList())
	require.Len(t, r.ConditionList(), 2)
	assert.Equal(t, RuleConditionKeyword, r.ConditionList()[0].Type)
	assert.Equal(t, "org", r.Scope())

	r.OrgID = 0
	assert.Equal(t, "global", r.Scope())

	// A hand-edited or empty JSON column reads as empty, never panics.
	raw := &RoutingRule{ModelPatterns: []byte("not json"), Conditions: []byte("{")}
	assert.Nil(t, raw.PatternList())
	assert.Nil(t, raw.ConditionList())

	empty := &RoutingRule{}
	assert.Nil(t, empty.PatternList())
	assert.Nil(t, empty.ConditionList())
	empty.SetConditionList(nil)
	assert.Equal(t, []byte("[]"), []byte(empty.Conditions))
}
