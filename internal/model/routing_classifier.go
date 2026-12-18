package model

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/datatypes"
)

// Routing classifier (migration 000144, docs/design/routing-decision-model.md):
// an external service that reads a request and assigns it labels — the task
// type, the sensitivity of its content — which a routing rule matches on
// (RuleConditionLabel). The rule engine's half is in the community repo: the
// Labeler seam and the condition type. The classifier client, the sampling
// and the admin API are the commercial overlay's.
const (
	// ClassifierModeShadow records what the classifier decided without letting
	// it decide: label conditions do not match, the ledger keeps the labels.
	ClassifierModeShadow = "shadow"
	// ClassifierModeEnforce lets the labels route.
	ClassifierModeEnforce = "enforce"
)

// Evaluation report states.
const (
	ClassifierEvalRunning = "running"
	ClassifierEvalDone    = "done"
	ClassifierEvalError   = "error"
)

// Bounds of one classifier; ValidateRoutingRule's reasoning applies — the
// request's text is sent to the classifier, so what is sent is bounded.
const (
	ClassifierMinTimeoutMS         = 50
	ClassifierMaxTimeoutMS         = 3000
	ClassifierDefaultTimeoutMS     = 500
	ClassifierDefaultMinConfidence = 0.6
	ClassifierDefaultExcerptChars  = 500
	ClassifierMaxExcerptChars      = 2000
	ClassifierMaxLabelKeys         = 16
	ClassifierMaxLabelValueRunes   = 64
	ClassifierMaxSendHeaders       = 20
	// ClassifierMaxSamples caps what one classifier may keep; the default is
	// ClassifierDefaultSamples.
	ClassifierMaxSamples     = 20000
	ClassifierDefaultSamples = 2000
	MaxClassifierNameRunes   = 64
	MaxClassifierDescRunes   = 255
	MaxClassifierModelRunes  = 128
	MaxClassifierEndpointLen = 512
)

// labelKeyRe is the shape of a label key ("task_type", "sensitivity"): what a
// rule's label condition names, and a JSON object key on every wire format.
var labelKeyRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)

// RoutingClassifier is one stored classifier (table routing_classifiers).
// org_id = 0 is a platform-level classifier every organization evaluates;
// otherwise it belongs to that organization. An organization's own classifier
// takes precedence over the platform's for a model they both cover.
type RoutingClassifier struct {
	ID int64 `gorm:"primaryKey" json:"id"`
	// (OrgID, Name) is unique — the same constraint the migration declares.
	OrgID       int64  `gorm:"not null;default:0;uniqueIndex:routing_classifiers_org_name_unique,priority:1" json:"org_id"`
	Name        string `gorm:"size:64;not null;uniqueIndex:routing_classifiers_org_name_unique,priority:2" json:"name"`
	Description string `gorm:"size:255;not null;default:''" json:"description"`
	// Status: 1 = enabled, 0 = disabled. No gorm default on purpose: a
	// classifier created disabled is written as 0.
	Status int16  `gorm:"not null" json:"status"`
	Mode   string `gorm:"size:16;not null;default:'shadow'" json:"mode"`
	// Endpoint is the classifier's HTTP(S) address; Credential is the bearer
	// token for it — plaintext, or a reference the secret resolver opens
	// (enc:, enc2://, sref:, vault://). Never echoed.
	Endpoint   string `gorm:"size:512;not null;default:''" json:"endpoint"`
	Credential string `gorm:"type:text;not null;default:''" json:"-"`
	// Model names the classifier model to ask for (the service may serve
	// several); "" lets the service choose.
	Model string `gorm:"size:128;not null;default:''" json:"model"`
	// TimeoutMS bounds one classification; the request waits for it.
	TimeoutMS int `gorm:"not null;default:500" json:"timeout_ms"`
	// MinConfidence is the floor a label's confidence must reach to count;
	// lower ones are reported as low-confidence and match nothing. No gorm
	// default: 0 ("trust everything") must be storable.
	MinConfidence float64 `gorm:"not null" json:"min_confidence"`
	// SampleRate is the fraction of classified requests kept as samples, and —
	// in shadow mode — the fraction classified at all. 0 = none.
	SampleRate float64 `gorm:"not null" json:"sample_rate"`
	// MaxSamples caps the samples kept; the oldest unlabelled go first.
	MaxSamples    int            `gorm:"not null;default:2000" json:"max_samples"`
	ModelPatterns datatypes.JSON `gorm:"not null;default:'[]'" json:"model_patterns"`
	// Labels is the vocabulary the classifier is asked for: a JSON object of
	// label key → the values it may take (the console's options and the
	// evaluation's classes; a service may answer a value not listed).
	Labels datatypes.JSON `gorm:"not null;default:'{}'" json:"labels"`
	// Config holds the request-shaping options (ClassifierConfig).
	Config    datatypes.JSON `gorm:"not null;default:'{}'" json:"config"`
	CreatedBy string         `gorm:"size:64;not null;default:''" json:"created_by"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

func (RoutingClassifier) TableName() string { return "routing_classifiers" }

// Scope names where a classifier lives ("global" for a platform-level one).
func (r RoutingClassifier) Scope() string {
	if r.OrgID == 0 {
		return "global"
	}
	return "org"
}

// PatternList decodes model_patterns: the requested names the classifier
// applies to (exact name, "prefix-*" or "*"); empty = every model. A stored
// value that does not parse reads as no patterns, which covers everything.
func (r *RoutingClassifier) PatternList() []string {
	if len(r.ModelPatterns) == 0 {
		return nil
	}
	var patterns []string
	if json.Unmarshal(r.ModelPatterns, &patterns) != nil {
		return nil
	}
	return patterns
}

// SetPatternList marshals the model patterns; none is stored as [], the
// empty list the column and the console expect (never JSON null).
func (r *RoutingClassifier) SetPatternList(patterns []string) {
	if patterns == nil {
		patterns = []string{}
	}
	b, _ := json.Marshal(patterns)
	r.ModelPatterns = datatypes.JSON(b)
}

// ClassifierConfig shapes what of the request is sent to the classifier.
type ClassifierConfig struct {
	// SendHeaders names request headers to pass along (case-insensitive) —
	// a task tag, a client name. Authorization is never among them.
	SendHeaders []string `json:"send_headers,omitempty"`
	// ExcerptChars bounds the request text sent, in runes; 0 = the default.
	ExcerptChars int `json:"excerpt_chars,omitempty"`
}

// ConfigOf decodes config with its defaults applied. A stored value that does
// not parse reads as the default config.
func (r *RoutingClassifier) ConfigOf() ClassifierConfig {
	cfg := ClassifierConfig{ExcerptChars: ClassifierDefaultExcerptChars}
	if len(r.Config) == 0 {
		return cfg
	}
	var stored ClassifierConfig
	if json.Unmarshal(r.Config, &stored) != nil {
		return cfg
	}
	if stored.ExcerptChars > 0 {
		cfg.ExcerptChars = stored.ExcerptChars
	}
	cfg.SendHeaders = stored.SendHeaders
	return cfg
}

// SetConfig marshals the config.
func (r *RoutingClassifier) SetConfig(cfg ClassifierConfig) {
	b, _ := json.Marshal(cfg)
	r.Config = datatypes.JSON(b)
}

// LabelMap decodes the vocabulary. A stored value that does not parse reads
// as an empty vocabulary.
func (r *RoutingClassifier) LabelMap() map[string][]string {
	out := map[string][]string{}
	if len(r.Labels) == 0 {
		return out
	}
	var stored map[string][]string
	if json.Unmarshal(r.Labels, &stored) != nil {
		return out
	}
	return stored
}

// LabelKeys lists the vocabulary's keys, sorted.
func (r *RoutingClassifier) LabelKeys() []string {
	keys := make([]string, 0, 16)
	for k := range r.LabelMap() {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// SetLabels marshals the vocabulary.
func (r *RoutingClassifier) SetLabels(labels map[string][]string) {
	b, _ := json.Marshal(labels)
	r.Labels = datatypes.JSON(b)
}

// ValidateRoutingClassifier checks a classifier against the write-time
// constraints of design §5, in the words of ValidateRoutingRule: short
// English sentences naming the offending field. The endpoint's shape is
// checked here; whether it may be reached is the outbound policy's call,
// made when the call is placed (and by the console's test button).
func ValidateRoutingClassifier(r *RoutingClassifier) error {
	if r == nil {
		return fmt.Errorf("classifier is required")
	}
	name := strings.TrimSpace(r.Name)
	if name == "" {
		return fmt.Errorf("name is required")
	}
	if utf8.RuneCountInString(name) > MaxClassifierNameRunes {
		return fmt.Errorf("name must be at most %d characters", MaxClassifierNameRunes)
	}
	if utf8.RuneCountInString(r.Description) > MaxClassifierDescRunes {
		return fmt.Errorf("description must be at most %d characters", MaxClassifierDescRunes)
	}
	if r.Status != 0 && r.Status != 1 {
		return fmt.Errorf("status must be 0 (disabled) or 1 (enabled)")
	}
	if r.OrgID < 0 {
		return fmt.Errorf("org_id must not be negative")
	}
	switch r.Mode {
	case ClassifierModeShadow, ClassifierModeEnforce:
	default:
		return fmt.Errorf("mode must be %s or %s", ClassifierModeShadow, ClassifierModeEnforce)
	}
	if err := validClassifierEndpoint(r.Endpoint); err != nil {
		return err
	}
	if utf8.RuneCountInString(r.Model) > MaxClassifierModelRunes {
		return fmt.Errorf("model must be at most %d characters", MaxClassifierModelRunes)
	}
	if r.TimeoutMS < ClassifierMinTimeoutMS || r.TimeoutMS > ClassifierMaxTimeoutMS {
		return fmt.Errorf("timeout_ms must be between %d and %d", ClassifierMinTimeoutMS, ClassifierMaxTimeoutMS)
	}
	if r.MinConfidence < 0 || r.MinConfidence > 1 {
		return fmt.Errorf("min_confidence must be between 0 and 1")
	}
	if r.SampleRate < 0 || r.SampleRate > 1 {
		return fmt.Errorf("sample_rate must be between 0 and 1")
	}
	if r.Mode == ClassifierModeShadow && r.SampleRate == 0 {
		return fmt.Errorf("sample_rate must be greater than 0 in shadow mode: a shadow classifier classifies only what it samples")
	}
	if r.MaxSamples < 1 || r.MaxSamples > ClassifierMaxSamples {
		return fmt.Errorf("max_samples must be between 1 and %d", ClassifierMaxSamples)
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

	labels := r.LabelMap()
	if len(labels) == 0 {
		return fmt.Errorf("labels must name at least one label key")
	}
	if len(labels) > ClassifierMaxLabelKeys {
		return fmt.Errorf("labels must hold at most %d keys", ClassifierMaxLabelKeys)
	}
	for key, values := range labels {
		if !labelKeyRe.MatchString(key) {
			return fmt.Errorf("labels.%s: a label key is lowercase letters, digits, '.', '_' or '-', and starts with a letter or digit", key)
		}
		if len(values) > MaxRuleValues {
			return fmt.Errorf("labels.%s: at most %d values", key, MaxRuleValues)
		}
		for _, v := range values {
			if strings.TrimSpace(v) == "" {
				return fmt.Errorf("labels.%s: values must be non-empty strings", key)
			}
			if utf8.RuneCountInString(v) > ClassifierMaxLabelValueRunes {
				return fmt.Errorf("labels.%s: a value must be at most %d characters", key, ClassifierMaxLabelValueRunes)
			}
		}
	}

	cfg := ClassifierConfig{ExcerptChars: ClassifierDefaultExcerptChars}
	if len(r.Config) > 0 {
		if json.Unmarshal(r.Config, &cfg) != nil {
			return fmt.Errorf("config must be a JSON object")
		}
		if cfg.ExcerptChars < 0 || cfg.ExcerptChars > ClassifierMaxExcerptChars {
			return fmt.Errorf("config.excerpt_chars must be between 0 (the default) and %d", ClassifierMaxExcerptChars)
		}
		if len(cfg.SendHeaders) > ClassifierMaxSendHeaders {
			return fmt.Errorf("config.send_headers must hold at most %d header names", ClassifierMaxSendHeaders)
		}
		for _, name := range cfg.SendHeaders {
			if !validHeaderName(name) || strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "X-Api-Key") {
				return fmt.Errorf("config.send_headers: %q is not a header the classifier may be sent", name)
			}
		}
	}
	return nil
}

// validClassifierEndpoint accepts an http(s) URL that carries nothing but an
// address: no credentials, query or fragment, which a saved classifier would
// replay on every call.
func validClassifierEndpoint(raw string) error {
	if len(raw) == 0 {
		return fmt.Errorf("endpoint is required")
	}
	if len(raw) > MaxClassifierEndpointLen {
		return fmt.Errorf("endpoint must be at most %d characters", MaxClassifierEndpointLen)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(raw, " \t\r\n") {
		return fmt.Errorf("endpoint must be an http(s) URL without credentials, query or fragment")
	}
	return nil
}

// RoutingClassifierSample is one request kept for labelling and evaluation
// (table routing_classifier_samples): what was sent to the classifier — the
// requested model, an excerpt of the text, the counts — what it answered at
// the time (Predicted), and the answer a person says is right (Gold: label
// key → value; incomplete until every key of interest is filled). Samples
// exist only while the classifier's sample_rate is above zero.
type RoutingClassifierSample struct {
	ID            int64          `gorm:"primaryKey" json:"id"`
	ClassifierID  int64          `gorm:"not null;index:routing_classifier_samples_classifier,priority:1" json:"classifier_id"`
	OrgID         int64          `gorm:"not null;default:0;index" json:"org_id"`
	Model         string         `gorm:"size:128;not null;default:''" json:"model"`
	Prompt        string         `gorm:"type:text;not null" json:"prompt"`
	ToolCount     int            `gorm:"not null;default:0" json:"tool_count"`
	ContextLength int64          `gorm:"not null;default:0" json:"context_length"`
	Gold          datatypes.JSON `gorm:"not null;default:'{}'" json:"gold"`
	Predicted     datatypes.JSON `gorm:"not null;default:'{}'" json:"predicted"`
	CreatedAt     time.Time      `json:"created_at"`
	LabeledAt     *time.Time     `json:"labeled_at,omitempty"`
	LabeledBy     string         `gorm:"size:64;not null;default:''" json:"labeled_by"`
}

func (RoutingClassifierSample) TableName() string { return "routing_classifier_samples" }

// GoldMap decodes a sample's gold labels.
func (s *RoutingClassifierSample) GoldMap() map[string]string {
	out := map[string]string{}
	if len(s.Gold) > 0 {
		_ = json.Unmarshal(s.Gold, &out)
	}
	return out
}

// RoutingClassifierEval is one evaluation report (table
// routing_classifier_evals): the classifier's answers on the labelled samples
// compared with the gold labels, for one label key. Kept per run, so a
// retrained model's report lines up with the ones before it.
type RoutingClassifierEval struct {
	ID            int64   `gorm:"primaryKey" json:"id"`
	ClassifierID  int64   `gorm:"not null;index" json:"classifier_id"`
	OrgID         int64   `gorm:"not null;default:0;index" json:"org_id"`
	LabelKey      string  `gorm:"size:64;not null" json:"label_key"`
	Status        string  `gorm:"size:16;not null" json:"status"`
	Samples       int     `gorm:"not null;default:0" json:"samples"`
	Correct       int     `gorm:"not null;default:0" json:"correct"`
	Accuracy      float64 `gorm:"not null" json:"accuracy"`
	LowConfidence int     `gorm:"not null;default:0" json:"low_confidence"`
	// PerLabel is, per class, {support, correct, precision, recall}; Confusion
	// is [{gold, predicted, count}] for every pair that occurred.
	PerLabel   datatypes.JSON `gorm:"not null;default:'{}'" json:"per_label"`
	Confusion  datatypes.JSON `gorm:"not null;default:'[]'" json:"confusion"`
	DurationMS int64          `gorm:"not null;default:0" json:"duration_ms"`
	Error      string         `gorm:"size:512;not null;default:''" json:"error,omitempty"`
	CreatedBy  string         `gorm:"size:64;not null;default:''" json:"created_by"`
	CreatedAt  time.Time      `json:"created_at"`
}

func (RoutingClassifierEval) TableName() string { return "routing_classifier_evals" }
