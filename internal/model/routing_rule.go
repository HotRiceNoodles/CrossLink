package model

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/datatypes"
)

// Routing rule actions (migration 000141, docs/design/
// routing-rules-and-channel-strategies.md §3.2). One matched rule does one
// thing: pin the request to a compute zone, or resolve a different model.
const (
	RuleActionPinZone      = "pin_zone"
	RuleActionRewriteModel = "rewrite_model"
)

// Routing rule condition types (design §3.2). All conditions of a rule must
// hold for the rule to match; an empty condition list matches everything.
const (
	RuleConditionKeyword       = "keyword"
	RuleConditionRegex         = "regex"
	RuleConditionHeader        = "header"
	RuleConditionTaskTag       = "task_tag"
	RuleConditionUser          = "user"
	RuleConditionTeam          = "team"
	RuleConditionProject       = "project"
	RuleConditionContextLength = "context_length"
	RuleConditionToolCount     = "tool_count"
	// RuleConditionLabel matches what the routing classifier assigned the
	// request (000144): its label Name holds one of Values. Without a
	// classifier in enforce mode the condition holds for no request.
	RuleConditionLabel = "label"
)

var ruleConditionTypes = map[string]bool{
	RuleConditionKeyword:       true,
	RuleConditionRegex:         true,
	RuleConditionHeader:        true,
	RuleConditionTaskTag:       true,
	RuleConditionUser:          true,
	RuleConditionTeam:          true,
	RuleConditionProject:       true,
	RuleConditionContextLength: true,
	RuleConditionToolCount:     true,
	RuleConditionLabel:         true,
}

// RoutingRule is one stored routing rule (table routing_rules). org_id = 0 is
// a platform-level rule in force for every organization; otherwise the rule
// belongs to that organization alone. Rules evaluate top-down by priority
// (ascending, ties by id) and the first match wins.
type RoutingRule struct {
	ID int64 `gorm:"primaryKey" json:"id"`
	// OrgID 0 = platform-level. (OrgID, Name) is unique — the same named
	// constraint the migration declares, so an AutoMigrate'd test schema
	// refuses the duplicates production refuses.
	OrgID       int64  `gorm:"not null;default:0;uniqueIndex:routing_rules_org_name_unique,priority:1" json:"org_id"`
	Name        string `gorm:"size:64;not null;uniqueIndex:routing_rules_org_name_unique,priority:2" json:"name"`
	Description string `gorm:"size:255;not null;default:''" json:"description"`
	// Status: 1 = enabled, 0 = disabled. No gorm default on purpose, so a rule
	// created disabled is written as 0 instead of the column default of 1.
	Status int16 `gorm:"not null" json:"status"`
	// Priority orders the evaluation; the admin reorder API numbers rules
	// 10, 20, 30…, so a small int beats a big one.
	Priority int `gorm:"not null;default:100" json:"priority"`
	// ModelPatterns is the JSON string array of model-name patterns (exact
	// name, "prefix-*" or "*") the rule applies to; empty array = all models.
	ModelPatterns datatypes.JSON `gorm:"not null;default:'[]'" json:"model_patterns"`
	// Conditions is the JSON array of RuleCondition objects; ALL must hold.
	Conditions  datatypes.JSON `gorm:"not null;default:'[]'" json:"conditions"`
	ActionType  string         `gorm:"size:32;not null" json:"action_type"`
	ActionValue string         `gorm:"size:255;not null" json:"action_value"`
	CreatedBy   string         `gorm:"size:64;not null;default:''" json:"created_by"`
	CreatedAt   time.Time      `json:"created_at"`
	UpdatedAt   time.Time      `json:"updated_at"`
}

func (RoutingRule) TableName() string { return "routing_rules" }

// Scope names where a rule lives in the admin API ("global" when it is a
// platform-level rule an org view must show read-only).
func (r RoutingRule) Scope() string {
	if r.OrgID == 0 {
		return "global"
	}
	return "org"
}

// PatternList decodes model_patterns. A stored value that does not parse (a
// hand-edited row) reads as no patterns — the rule then applies to all
// models, which is what an empty list means anyway.
func (r *RoutingRule) PatternList() []string {
	if len(r.ModelPatterns) == 0 {
		return nil
	}
	var patterns []string
	if json.Unmarshal(r.ModelPatterns, &patterns) != nil {
		return nil
	}
	return patterns
}

// SetPatternList marshals the model patterns.
func (r *RoutingRule) SetPatternList(patterns []string) {
	b, _ := json.Marshal(patterns)
	r.ModelPatterns = datatypes.JSON(b)
}

// ConditionList decodes conditions. A stored value that does not parse reads
// as no conditions.
func (r *RoutingRule) ConditionList() []RuleCondition {
	if len(r.Conditions) == 0 {
		return nil
	}
	var conds []RuleCondition
	if json.Unmarshal(r.Conditions, &conds) != nil {
		return nil
	}
	return conds
}

// SetConditionList marshals the conditions.
func (r *RoutingRule) SetConditionList(conds []RuleCondition) {
	if conds == nil {
		conds = []RuleCondition{}
	}
	b, _ := json.Marshal(conds)
	r.Conditions = datatypes.JSON(b)
}

// RuleCondition is one condition of a routing rule; the fields a condition
// reads depend on its Type (design §3.2). Min/Max are pointers so 0 stays
// distinguishable from "no bound".
type RuleCondition struct {
	Type string `json:"type"`
	// keyword: any of Values occurs in the prompt (case-insensitive).
	Values []string `json:"values,omitempty"`
	// regex / task_tag: the pattern / the expected tag value.
	Value string `json:"value,omitempty"`
	// header: the header Name, with Op (eq | contains | exists) against Value.
	// label: the classifier's label the condition reads (with Values).
	Name string `json:"name,omitempty"`
	Op   string `json:"op,omitempty"`
	// user / team / project: the caller belongs to one of these ids.
	IDs []int64 `json:"ids,omitempty"`
	// context_length / tool_count: the count sits in [Min, Max]; nil or 0 =
	// unbounded on that side.
	Min *int64 `json:"min,omitempty"`
	Max *int64 `json:"max,omitempty"`
}

// header name characters forbidden by RFC 7230's token definition.
const headerSepars = "()<>@,;:\\\"/[]?={}"

// Validation bounds. They keep a rule's compiled form and its evaluation
// bounded: a rule is loaded into memory and matched against request text.
const (
	MaxRuleConditions     = 16
	MaxRuleValues         = 50
	MaxRuleValueRunes     = 256
	MaxRuleIDs            = 200
	MaxRulePatterns       = 50
	MaxRulePatternRunes   = 256
	MaxRuleRegexBytes     = 512
	MaxRuleNameRunes      = 64
	MaxRuleDescRunes      = 255
	MaxRuleActionValueRun = 255
)

// ValidateRoutingRule checks a rule against the write-time constraints of
// design §7. Errors are short English sentences usable in a 400 body, naming
// the offending field (e.g. "conditions[1].regex: invalid pattern: ...").
// It lives in package model so the community engine (skip invalid stored
// rules) and the commercial admin handler (reject invalid writes) share one
// definition of "valid".
func ValidateRoutingRule(r *RoutingRule) error {
	if r == nil {
		return fmt.Errorf("rule is required")
	}
	name := r.Name
	if utf8.RuneCountInString(strings.TrimSpace(name)) == 0 {
		return fmt.Errorf("name is required")
	}
	if utf8.RuneCountInString(name) > MaxRuleNameRunes {
		return fmt.Errorf("name must be at most %d characters", MaxRuleNameRunes)
	}
	if utf8.RuneCountInString(r.Description) > MaxRuleDescRunes {
		return fmt.Errorf("description must be at most %d characters", MaxRuleDescRunes)
	}
	if r.Status != 0 && r.Status != 1 {
		return fmt.Errorf("status must be 0 (disabled) or 1 (enabled)")
	}
	if r.OrgID < 0 {
		return fmt.Errorf("org_id must not be negative")
	}
	switch r.ActionType {
	case RuleActionPinZone:
		if !ValidComputeZone(r.ActionValue) || r.ActionValue == "" {
			return fmt.Errorf("action_value must be %s or %s for a pin_zone rule", ComputeZoneInternalOwned, ComputeZoneExternalCloud)
		}
	case RuleActionRewriteModel:
		if strings.TrimSpace(r.ActionValue) == "" {
			return fmt.Errorf("action_value must name the target model for a rewrite_model rule")
		}
		if utf8.RuneCountInString(r.ActionValue) > MaxRuleActionValueRun {
			return fmt.Errorf("action_value must be at most %d characters", MaxRuleActionValueRun)
		}
	default:
		return fmt.Errorf("action_type must be %s or %s", RuleActionPinZone, RuleActionRewriteModel)
	}

	patterns := r.PatternList()
	if len(patterns) > MaxRulePatterns {
		return fmt.Errorf("model_patterns must hold at most %d patterns", MaxRulePatterns)
	}
	for i, p := range patterns {
		if strings.TrimSpace(p) == "" {
			return fmt.Errorf("model_patterns[%d]: every pattern must be a non-empty string", i)
		}
		if utf8.RuneCountInString(p) > MaxRulePatternRunes {
			return fmt.Errorf("model_patterns[%d]: pattern must be at most %d characters", i, MaxRulePatternRunes)
		}
	}

	conds := r.ConditionList()
	if len(conds) > MaxRuleConditions {
		return fmt.Errorf("conditions must hold at most %d conditions", MaxRuleConditions)
	}
	for i := range conds {
		if err := validateRuleCondition(i, &conds[i]); err != nil {
			return err
		}
	}
	return nil
}

// validateRuleCondition checks one condition's required fields. The error (if
// any) names the condition's index, so a 400 body points at the exact entry.
func validateRuleCondition(i int, c *RuleCondition) error {
	prefix := fmt.Sprintf("conditions[%d]", i)
	if !ruleConditionTypes[c.Type] {
		return fmt.Errorf("%s: unknown condition type %q", prefix, c.Type)
	}
	switch c.Type {
	case RuleConditionKeyword:
		if len(c.Values) == 0 {
			return fmt.Errorf("%s (keyword): at least one value is required", prefix)
		}
		if len(c.Values) > MaxRuleValues {
			return fmt.Errorf("%s (keyword): at most %d values", prefix, MaxRuleValues)
		}
		for j, v := range c.Values {
			if utf8.RuneCountInString(v) > MaxRuleValueRunes {
				return fmt.Errorf("%s (keyword): values[%d] must be at most %d characters", prefix, j, MaxRuleValueRunes)
			}
		}
	case RuleConditionRegex:
		if strings.TrimSpace(c.Value) == "" {
			return fmt.Errorf("%s (regex): a pattern is required", prefix)
		}
		if len(c.Value) > MaxRuleRegexBytes {
			return fmt.Errorf("%s (regex): pattern must be at most %d bytes", prefix, MaxRuleRegexBytes)
		}
		if _, err := regexp.Compile(c.Value); err != nil {
			return fmt.Errorf("%s (regex): invalid pattern: %v", prefix, err)
		}
	case RuleConditionHeader:
		if strings.TrimSpace(c.Name) == "" || !validHeaderName(c.Name) {
			return fmt.Errorf("%s (header): name must be a valid HTTP header name", prefix)
		}
		switch c.Op {
		case "", "eq", "contains":
			if strings.TrimSpace(c.Value) == "" {
				return fmt.Errorf("%s (header): value is required for %s", prefix, opOrDefault(c.Op))
			}
		case "exists":
			// no value needed
		default:
			return fmt.Errorf("%s (header): op must be eq, contains or exists", prefix)
		}
	case RuleConditionTaskTag:
		if strings.TrimSpace(c.Value) == "" {
			return fmt.Errorf("%s (task_tag): value is required", prefix)
		}
	case RuleConditionLabel:
		if !labelKeyRe.MatchString(c.Name) {
			return fmt.Errorf("%s (label): name must be a label key the classifier assigns", prefix)
		}
		if len(c.Values) == 0 {
			return fmt.Errorf("%s (label): at least one value is required", prefix)
		}
		if len(c.Values) > MaxRuleValues {
			return fmt.Errorf("%s (label): at most %d values", prefix, MaxRuleValues)
		}
		for j, v := range c.Values {
			if strings.TrimSpace(v) == "" {
				return fmt.Errorf("%s (label): values[%d] must not be empty", prefix, j)
			}
			if utf8.RuneCountInString(v) > MaxRuleValueRunes {
				return fmt.Errorf("%s (label): values[%d] must be at most %d characters", prefix, j, MaxRuleValueRunes)
			}
		}
	case RuleConditionUser, RuleConditionTeam, RuleConditionProject:
		if len(c.IDs) == 0 {
			return fmt.Errorf("%s (%s): at least one id is required", prefix, c.Type)
		}
		if len(c.IDs) > MaxRuleIDs {
			return fmt.Errorf("%s (%s): at most %d ids", prefix, c.Type, MaxRuleIDs)
		}
		for _, id := range c.IDs {
			if id <= 0 {
				return fmt.Errorf("%s (%s): ids must be positive", prefix, c.Type)
			}
		}
	case RuleConditionContextLength, RuleConditionToolCount:
		if c.Min != nil && *c.Min < 0 {
			return fmt.Errorf("%s (%s): min must not be negative", prefix, c.Type)
		}
		if c.Max != nil && *c.Max < 0 {
			return fmt.Errorf("%s (%s): max must not be negative", prefix, c.Type)
		}
		// 0 and an absent field both mean "unbounded on this side", so a
		// condition needs a positive bound on at least one side to bound
		// anything.
		if !positiveBound(c.Min) && !positiveBound(c.Max) {
			return fmt.Errorf("%s (%s): a min or max greater than 0 is required", prefix, c.Type)
		}
		if c.Min != nil && c.Max != nil && positiveBound(c.Min) && positiveBound(c.Max) && *c.Min > *c.Max {
			return fmt.Errorf("%s (%s): min must not exceed max", prefix, c.Type)
		}
	}
	return nil
}

// positiveBound reports whether a range edge is a bound at all (nil and 0
// both read as unbounded).
func positiveBound(v *int64) bool { return v != nil && *v > 0 }

func opOrDefault(op string) string {
	if op == "" {
		return "eq"
	}
	return op
}

// validHeaderName reports whether name is an RFC 7230 token, the shape an
// HTTP header field-name must have.
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if r <= ' ' || r >= 127 || strings.ContainsRune(headerSepars, r) {
			return false
		}
	}
	return true
}
