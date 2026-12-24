package guardrail

// maxCheckContent caps how much of a text one check inspects, in runes. Past
// it the request is rejected (oversize policy reject, strict coverage, or a
// response under the strict stream mode) or only its prefix is inspected and
// every result is flagged Truncated.
const maxCheckContent = 500000 // 500K runes

// maxLinearCheckRunes is the inspection budget of one check made only of
// local scans (LocalScanner), in runes × units: every unit is one scan of the
// whole text at the cost of a 200-word keyword list, about 60–80 ms per MB
// (BenchmarkInspection), so two units over 5M runes cost what one unit over
// 10M does and a 10,000-word list counts as 50. 10M is 0.6–0.8 s — inside
// the 2 s default request budget, which matters because a local scan cannot
// be cancelled out of: a check that overruns it is skipped under fail-open,
// uninspected.
const maxLinearCheckRunes = 10000000

// maxLinearCheckContent is that budget for a single unit, and so the cap
// however little scanning the rules do: 5M runes is about 1.25M tokens of
// code — every request below the 10 MiB body limit but a near-ASCII one of
// 5–10 MiB.
const maxLinearCheckContent = 5000000 // 5M runes

// LocalScanner is implemented by engines whose check is scans of the text on
// this host — no network, no model — so that inspecting more text costs time
// in proportion to its length and nothing else. Such engines share the budget
// above. ScanCost is what one check costs in the units above, or 0 for an
// engine that is no cheap local scan after all: a regex keyword list (about
// 1 MB/s, 20× a word list), one that sends the text away (model_review,
// openai_moderation, webhook) or has a budget of its own (kb_poisoning,
// frozen at 500K runes).
type LocalScanner interface {
	ScanCost() int
}

// The unit, as each engine counts it. A unit is one scan of the text at the
// cost of a 200-word keyword list; the per-engine counts come from what each
// scans: a word list one strings.Index pass per word, credential patterns one
// regex pass each (about five passes' worth per pattern).
const (
	keywordWordsPerUnit       = 200
	credentialPatternsPerUnit = 32
)

// inspectionLimitFor is how many runes of the text this check may inspect.
func (s *GuardrailService) inspectionLimitFor(rules []GuardrailRule) int {
	units := 0
	for _, r := range rules {
		eng, err := s.getEngine(r)
		if err != nil {
			return maxCheckContent
		}
		scanner, ok := eng.(LocalScanner)
		if !ok {
			return maxCheckContent
		}
		if cost := scanner.ScanCost(); cost > 0 {
			units += cost
		} else {
			return maxCheckContent
		}
	}
	if units == 0 {
		return maxLinearCheckContent
	}
	return min(max(maxLinearCheckRunes/units, maxCheckContent), maxLinearCheckContent)
}
