package router

import (
	"context"
	"net/http"

	"github.com/crosslink/internal/model"
)

// The classifier hook of the rule engine (migration 000144, docs/design/
// routing-decision-model.md §3): the seam through which an external service's
// labels reach the label conditions. The engine owns WHEN a request is
// classified (once, memoized on its state holder, only when a label condition
// or a sampling classifier needs it) and what the ledger is told; the
// Labeler owns HOW — which classifier serves the org, the call, shadow
// sampling. nil (the Community default) turns labels off: a label condition
// then holds for no request, and a deployment without classifiers runs exactly
// as before.

// Labeler classifies one request for one organization. Safe for concurrent
// use; the commercial overlay's classifier service implements it.
type Labeler interface {
	// Active reports whether an enabled classifier serves the org — its own
	// or the platform's. The traits middleware asks this on EVERY gateway
	// request: it answers from a cache, and must never fail.
	Active(orgID int64) bool
	// Labels classifies req. A zero result means nothing to record: no
	// classifier covers the model, the request was not sampled, or there was
	// no text to classify. A failure returns the classifier's identity plus
	// the error, so the ledger can record that the classifier was asked and
	// did not answer; labels are then absent, the label conditions fail, and
	// the request goes on to the other rules.
	Labels(ctx context.Context, orgID int64, req LabelRequest) (LabelResult, error)
}

// LabelRequest is what a classification is given of the request: the engine's
// view of it, after the body's traits were read.
type LabelRequest struct {
	Model  string
	Prompt string
	// Headers is the whole request header set; which of it leaves the gateway
	// is the classifier's config (ClassifierConfig.SendHeaders).
	Headers http.Header
	// ContextLength is the input estimate the context_length conditions use.
	ContextLength int
	ToolCount     int
	// Probe is the admin's simulator asking: classify regardless of the
	// shadow sampling, and keep no sample.
	Probe bool
}

// LabelResult is one classification: the labels above the classifier's
// confidence floor (lower ones are named in LowConfidence and match nothing).
type LabelResult struct {
	ClassifierID   int64              `json:"classifier_id"`
	ClassifierName string             `json:"classifier_name"`
	Mode           string             `json:"mode"`
	Version        string             `json:"version,omitempty"`
	Labels         map[string]string  `json:"labels,omitempty"`
	Confidence     map[string]float64 `json:"confidence,omitempty"`
	LowConfidence  []string           `json:"low_confidence,omitempty"`
	DurationMS     int64              `json:"duration_ms"`
}

// Shadow reports whether the classifier records without deciding.
func (r LabelResult) Shadow() bool { return r.Mode == model.ClassifierModeShadow }

// WouldMatch names the rule a shadow classifier WOULD have let match had it
// been enforcing: the first rule, in evaluation order, whose conditions all
// hold once its label conditions are read against the shadow labels. null =
// no rule with a label condition would have matched.
type WouldMatch struct {
	RuleID      int64  `json:"rule_id"`
	RuleName    string `json:"rule_name"`
	ActionType  string `json:"action_type"`
	ActionValue string `json:"action_value"`
	// DecidedRuleID is the rule that actually shaped the request (0 = none):
	// a would-match above it in the order is the shadow decision's own pick,
	// one below it would never have fired.
	DecidedRuleID int64 `json:"decided_rule_id"`
}

// LabelTrace is what the ledger records of a classification.
type LabelTrace struct {
	LabelResult
	// Error is why the classifier's labels are absent (unreachable, timed
	// out, an answer that does not parse); "" when it answered.
	Error string `json:"error,omitempty"`
	// WouldMatch is set by a shadow classifier only.
	WouldMatch *WouldMatch `json:"would_match,omitempty"`
}
