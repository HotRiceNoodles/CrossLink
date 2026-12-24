package guardrail

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"gorm.io/datatypes"
)

func limitOf(rules ...GuardrailRule) int {
	s := NewGuardrailService(nil, nil)
	return s.inspectionLimitFor(rules)
}

// ruleOf is a rule for both directions that blocks on a hit, as rules are
// seeded; only the engine and its config differ.
func ruleOf(id int64, ruleType, config string) GuardrailRule {
	return GuardrailRule{ID: id, Name: fmt.Sprintf("%s-%d", ruleType, id), Type: ruleType, Config: datatypes.JSON(config), Direction: "both", Severity: "high", Action: "block"}
}

const wordList = `{"blocklist":["SECRET"],"case_sensitive":true}`
const regexList = `{"blocklist":["SECRET\\d+"],"use_regex":true}`

// localScanRules is one rule per community engine that is a local scan: a
// one-word list, the built-in credential patterns and a length rule — one
// unit each.
var localScanRules = []GuardrailRule{
	ruleOf(1, "keyword_filter", wordList),
	ruleOf(2, "credential_detection", `{}`),
	ruleOf(3, "content_length", `{}`),
}

func wordListRule(id int64, words int) GuardrailRule {
	blocklist := make([]string, words)
	for i := range blocklist {
		blocklist[i] = fmt.Sprintf("forbiddenterm%05d", i)
	}
	return ruleOf(id, "keyword_filter", string(mustJSON(keywordConfig{Blocklist: blocklist})))
}

func mustJSON(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

// The budget is runes × units of scanning: every unit is one scan of the
// whole text, so more scanning — more rules, or a longer word list — means
// fewer runes each, down to the base limit.
func TestInspectionLimit_LocalScansShareABudget(t *testing.T) {
	if got := limitOf(localScanRules[0]); got != maxLinearCheckContent {
		t.Fatalf("one unit: limit %d, want the cap %d", got, maxLinearCheckContent)
	}
	if got := limitOf(localScanRules...); got != maxLinearCheckRunes/3 {
		t.Fatalf("three units: limit %d, want a third of the budget %d", got, maxLinearCheckRunes/3)
	}
	many := make([]GuardrailRule, 0, maxLinearCheckRunes/maxCheckContent+1)
	for i := 0; i < maxLinearCheckRunes/maxCheckContent; i++ {
		many = append(many, ruleOf(int64(i+100), "keyword_filter", wordList))
	}
	if got := limitOf(many...); got != maxCheckContent {
		t.Fatalf("%d units: limit %d, want the base limit %d", len(many), got, maxCheckContent)
	}

	// A word list is one unit per 200 words: one long list costs what many
	// rules do — a 10,000-word list as much as the whole budget at the base
	// limit, where one of its checks already takes 1.3 s
	// (BenchmarkInspectionTenThousandWords).
	for _, tc := range []struct{ words, want int }{
		{200, maxLinearCheckContent},
		{1000, maxLinearCheckRunes / 5},
		{10000, maxCheckContent},
	} {
		if got := limitOf(wordListRule(50, tc.words)); got != tc.want {
			t.Fatalf("a %d-word list: limit %d, want %d", tc.words, got, tc.want)
		}
	}
}

// probeEngine is an engine that builds fine and is no local scan.
type probeEngine struct{}

func (probeEngine) Name() string { return "limit_probe" }
func (probeEngine) Check(context.Context, string, Direction, string) (*GuardrailResult, error) {
	return &GuardrailResult{}, nil
}

func init() {
	RegisterEngine("limit_probe", func(json.RawMessage) (GuardrailEngine, error) { return probeEngine{}, nil })
}

// Anything that is not a cheap local scan keeps the base limit for the whole
// check: a regex keyword list, an engine that never said it was one, an
// engine that is not registered or fails to build.
func TestInspectionLimit_AnythingElseKeepsTheBaseLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		rule GuardrailRule
	}{
		{"regex keyword list", ruleOf(9, "keyword_filter", regexList)},
		{"engine that is no local scan", GuardrailRule{ID: 10, Type: "limit_probe"}},
		{"engine nobody registered", GuardrailRule{ID: 11, Type: "kb_poisoning"}},
		{"engine that fails to build", ruleOf(13, "keyword_filter", `{not json`)},
	} {
		rules := append([]GuardrailRule(nil), localScanRules...)
		if got := limitOf(append(rules, tc.rule)...); got != maxCheckContent {
			t.Fatalf("%s among local scans: limit %d, want the base limit %d", tc.name, got, maxCheckContent)
		}
	}
	if got := limitOf(); got != maxLinearCheckContent {
		t.Fatalf("no rule: limit %d, want %d", got, maxLinearCheckContent)
	}
}

func localScanService(oversize string, rules ...GuardrailRule) *GuardrailService {
	s := NewGuardrailService(nil, nil)
	s.oversizeAction.Store(oversize)
	s.loadedAt = time.Now()
	s.rules = rules
	return s
}

// A marker well past the base limit — the tail of a long agent context — is
// found by local scans, whichever oversize policy is set, and the result is
// not flagged partial.
func TestCheck_LocalScansInspectPastTheBaseLimit(t *testing.T) {
	content := strings.Repeat("x", maxCheckContent+10) + "SECRET"
	for _, oversize := range []string{"truncate", "reject"} {
		s := localScanService(oversize, localScanRules...)
		res, err := s.Check(context.Background(), &CheckRequest{Content: content, Direction: DirectionRequest})
		if err != nil {
			t.Fatalf("%s: %v", oversize, err)
		}
		if !res.Blocked || res.RuleName != localScanRules[0].Name {
			t.Fatalf("%s: the marker beyond the base limit must be found by the keyword rule, got %+v", oversize, res)
		}
		if res.Truncated {
			t.Fatalf("%s: %d runes is within the local scans' budget, got Truncated: %+v", oversize, len(content), res)
		}
	}
}

// The budget is a limit: past it the prefix is inspected and the result is
// flagged, or the request is refused naming the limit that applied. One rule
// has the whole budget, so the limit here is the cap.
func TestCheck_LocalScansStillStopAtTheirBudget(t *testing.T) {
	content := strings.Repeat("x", maxLinearCheckContent+11) + "SECRET"
	res, err := localScanService("truncate", localScanRules[0]).Check(context.Background(), &CheckRequest{Content: content, Direction: DirectionRequest})
	if err != nil {
		t.Fatal(err)
	}
	if res.Blocked {
		t.Fatalf("a marker past the budget is not inspected and must not be claimed as found: %+v", res)
	}
	if !res.Truncated {
		t.Fatalf("content past the budget must be flagged Truncated: %+v", res)
	}

	res, err = localScanService("reject", localScanRules[0]).Check(context.Background(), &CheckRequest{Content: content, Direction: DirectionRequest})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Blocked || res.RuleName != "guardrail_oversize" || !strings.Contains(res.Reason, fmt.Sprintf("(%d runes)", maxLinearCheckContent)) {
		t.Fatalf("reject must refuse past the budget and name it, got %+v", res)
	}
}

// A regex keyword list is 20× the cost of a word list: it keeps the base
// limit even when it is the only rule.
func TestCheck_RegexKeywordListKeepsTheBaseLimit(t *testing.T) {
	content := strings.Repeat("x", maxCheckContent+10) + "SECRET123"
	res, err := localScanService("truncate", ruleOf(21, "keyword_filter", regexList)).Check(context.Background(), &CheckRequest{Content: content, Direction: DirectionRequest})
	if err != nil {
		t.Fatal(err)
	}
	if res.Blocked || !res.Truncated {
		t.Fatalf("a regex list inspects the base limit only: the tail marker is not found and the result is flagged, got %+v", res)
	}
	res, err = localScanService("reject", ruleOf(21, "keyword_filter", regexList)).Check(context.Background(), &CheckRequest{Content: content, Direction: DirectionRequest})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Blocked || !strings.Contains(res.Reason, fmt.Sprintf("(%d runes)", maxCheckContent)) {
		t.Fatalf("reject must refuse past the base limit and name it, got %+v", res)
	}
}

// A length rule judges the text as sent, not the prefix the other rules
// inspect: handed the prefix it measured the prefix, and let a text longer
// than its own maximum through.
func TestCheck_LengthRuleJudgesTheWholeText(t *testing.T) {
	// Three rules: a third of the budget is inspected. The length maximum sits
	// above that, so only the real length can trip it.
	rules := []GuardrailRule{
		localScanRules[0],
		localScanRules[1],
		ruleOf(3, "content_length", `{"max_input_chars":4000000}`),
	}
	res, err := localScanService("truncate", rules...).Check(context.Background(), &CheckRequest{
		Content: strings.Repeat("x", 4500000), Direction: DirectionRequest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Blocked || res.RuleName != rules[2].Name || !strings.Contains(res.Reason, "4500000 exceeds max 4000000") {
		t.Fatalf("the length rule must see all 4500000 runes, got %+v", res)
	}
}
