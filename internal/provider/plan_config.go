package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Plan-pool section of providers.extra_config (design §4.3,
// docs/design/coding-token-plan-pool.md). The keys below turn a provider into
// a plan pool host, tune its affinity and switch budgets, and describe its
// wildcard passthrough. ValidatePlanConfig is the write half (every provider
// write path runs it through ValidateCommonExtraConfig); ParsePlanConfig is
// the read half, which falls back to the defaults on a value that slipped
// past validation so the request path never sees a half-usable config.

const (
	// DefaultAffinityTTL is the sliding TTL of a session's account binding.
	DefaultAffinityTTL = 30 * time.Minute
	MinAffinityTTL     = 60 * time.Second
	MaxAffinityTTL     = 24 * time.Hour

	// DefaultPoolMaxSwitches caps the free in-pool account switches of one
	// request when pool_max_switches is not configured; the effective cap is
	// min(enabled accounts, this).
	DefaultPoolMaxSwitches = 5
	MinPoolMaxSwitches     = 1
	MaxPoolMaxSwitches     = 32

	MaxCustomQuotaPatterns = 32
	MaxQuotaPatternLen     = 256
	MaxWildcardAllowlist   = 512
	MaxCatalogModels       = 512
	maxPlanListModelName   = 128
)

// QuotaClass is the plan-failure class an upstream error was classified into
// (design §8.2). It decides which circuit opens and for how long: rpm_burst
// and model_scoped open the (account, model) circuit; the quota windows and
// auth_invalid open the account-wide one. "" = no plan failure.
type QuotaClass string

const (
	QuotaClassRPMBurst    QuotaClass = "rpm_burst"
	QuotaClass5h          QuotaClass = "quota_5h"
	QuotaClassWeekly      QuotaClass = "quota_weekly"
	QuotaClassMonthly     QuotaClass = "quota_monthly"
	QuotaClassAuthInvalid QuotaClass = "auth_invalid"
	QuotaClassModelScoped QuotaClass = "model_scoped"
)

// AccountWide reports whether the failure exhausts the account for every
// model, so the pool has to move on to a different account.
func (c QuotaClass) AccountWide() bool {
	switch c {
	case QuotaClass5h, QuotaClassWeekly, QuotaClassMonthly, QuotaClassAuthInvalid:
		return true
	}
	return false
}

func (c QuotaClass) valid() bool {
	switch c {
	case QuotaClassRPMBurst, QuotaClass5h, QuotaClassWeekly, QuotaClassMonthly,
		QuotaClassAuthInvalid, QuotaClassModelScoped:
		return true
	}
	return false
}

// Fields a QuotaPattern can test on a ProviderError. Same vocabulary as the
// error_classification_rules table, with the same matching semantics.
const (
	MatchStatus  = "status"
	MatchCode    = "code"
	MatchType    = "type"
	MatchMessage = "message"
)

// QuotaPattern is one rule assigning a QuotaClass to an upstream error.
// status / code / type compare exactly, case-insensitively; message is a
// substring test. With Regex set, Pattern is a Go RE2 expression matched
// against the field. The raw body never takes part: it is unbounded vendor
// output, and a rule that only fires on it cannot be reproduced from the
// fields the admin UI shows.
type QuotaPattern struct {
	Class      QuotaClass `json:"class"`
	MatchField string     `json:"match_field"`
	Pattern    string     `json:"pattern"`
	Regex      bool       `json:"regex,omitempty"`

	re *regexp.Regexp // Pattern compiled; set by compile
}

// Matches reports whether the error's MatchField value satisfies Pattern.
func (p QuotaPattern) Matches(pe *ProviderError) bool {
	var value string
	switch p.MatchField {
	case MatchStatus:
		value = strconv.Itoa(pe.StatusCode)
	case MatchCode:
		value = pe.Code
	case MatchType:
		value = pe.Type
	case MatchMessage:
		value = pe.Message
	default:
		return false
	}
	if value == "" {
		return false
	}
	if !p.Regex {
		if p.MatchField == MatchMessage {
			return strings.Contains(strings.ToLower(value), strings.ToLower(p.Pattern))
		}
		return strings.EqualFold(value, p.Pattern)
	}
	re := p.re
	if re == nil {
		re = regexp.MustCompile(p.Pattern) // Pattern is compile-checked before it gets here
	}
	return re.MatchString(value)
}

func (p *QuotaPattern) compile() error {
	if !p.Regex {
		return nil
	}
	re, err := regexp.Compile(p.Pattern)
	if err != nil {
		return fmt.Errorf("does not compile: %w", err)
	}
	p.re = re
	return nil
}

// PlanConfig is the decoded plan-pool section of one provider's extra_config.
type PlanConfig struct {
	// PlanMode: the provider hosts a pool in provider_accounts. When the pool
	// is empty the provider falls back to its own api_key.
	PlanMode bool
	// PlanPreset selects the built-in vendor rules of the quota classifier.
	PlanPreset string
	// AffinityTTL is the sliding TTL of the session → account binding.
	AffinityTTL time.Duration
	// PoolMaxSwitches caps the free in-pool switches of one request; 0 =
	// min(enabled accounts, DefaultPoolMaxSwitches), resolved when the pool is
	// expanded because it depends on the pool's size.
	PoolMaxSwitches int
	// WildcardEnabled: the provider's "*" / "prefix*" mappings may serve model
	// names that have no mapping of their own.
	WildcardEnabled bool
	// WildcardAllowlist bounds the names a wildcard mapping may serve (exact
	// or "prefix*"); empty admits every name.
	WildcardAllowlist []string
	// CatalogModels are concrete model names a wildcard provider serves; they
	// are listed in /v1/models because they have no mapping row to be listed
	// from.
	CatalogModels []string
	// CustomQuotaPatterns are evaluated before the preset's built-in rules.
	CustomQuotaPatterns []QuotaPattern
}

type planExtraConfig struct {
	PlanMode            bool
	PlanPreset          string
	AffinityTTLSeconds  json.Number
	PoolMaxSwitches     json.Number
	WildcardEnabled     bool
	WildcardAllowlist   []string
	CatalogModels       []string
	CustomQuotaPatterns []QuotaPattern
}

// decodePlanConfig reads the plan-pool keys of a provider's extra_config.
// notObject reports an extra_config that is not a JSON object at all: that
// belongs to whichever validator owns the column, and carries no plan config.
// A plan key with the wrong SHAPE is this package's error — the run-time
// parser would otherwise drop the key silently. Numeric keys decode as
// json.Number: the admin form seeds untouched defaults as JSON strings
// ("1800" not 1800), the quirk numIn already tolerates.
func decodePlanConfig(extraConfig []byte) (cfg planExtraConfig, notObject bool, err error) {
	raw := bytes.TrimSpace(extraConfig)
	if len(raw) == 0 || isJSONNull(raw) {
		return cfg, false, nil
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil || top == nil {
		return cfg, true, nil
	}
	if v, ok := top["plan_mode"]; ok && !isJSONNull(v) {
		if json.Unmarshal(v, &cfg.PlanMode) != nil {
			return cfg, false, fmt.Errorf("plan_mode must be a boolean")
		}
	}
	if v, ok := top["plan_preset"]; ok && !isJSONNull(v) {
		if json.Unmarshal(v, &cfg.PlanPreset) != nil {
			return cfg, false, fmt.Errorf("plan_preset must be a string")
		}
	}
	if v, ok := top["affinity_ttl_seconds"]; ok && !isJSONNull(v) {
		if json.Unmarshal(v, &cfg.AffinityTTLSeconds) != nil {
			return cfg, false, fmt.Errorf("affinity_ttl_seconds must be a number")
		}
	}
	if v, ok := top["pool_max_switches"]; ok && !isJSONNull(v) {
		if json.Unmarshal(v, &cfg.PoolMaxSwitches) != nil {
			return cfg, false, fmt.Errorf("pool_max_switches must be a number")
		}
	}
	if v, ok := top["wildcard_enabled"]; ok && !isJSONNull(v) {
		if json.Unmarshal(v, &cfg.WildcardEnabled) != nil {
			return cfg, false, fmt.Errorf("wildcard_enabled must be a boolean")
		}
	}
	if v, ok := top["wildcard_allowlist"]; ok && !isJSONNull(v) {
		if json.Unmarshal(v, &cfg.WildcardAllowlist) != nil {
			return cfg, false, fmt.Errorf("wildcard_allowlist must be an array of model names")
		}
	}
	if v, ok := top["catalog_models"]; ok && !isJSONNull(v) {
		if json.Unmarshal(v, &cfg.CatalogModels) != nil {
			return cfg, false, fmt.Errorf("catalog_models must be an array of model names")
		}
	}
	if v, ok := top["custom_quota_patterns"]; ok && !isJSONNull(v) {
		if json.Unmarshal(v, &cfg.CustomQuotaPatterns) != nil {
			return cfg, false, fmt.Errorf("custom_quota_patterns must be an array of {class, match_field, pattern[, regex]} rules")
		}
	}
	return cfg, false, nil
}

// ValidatePlanConfig is the write half for the plan-pool keys of
// providers.extra_config.
func ValidatePlanConfig(extraConfig []byte) error {
	cfg, notObject, err := decodePlanConfig(extraConfig)
	if notObject {
		return nil // malformed extra_config as a whole is not this validator's lane
	}
	if err != nil {
		return err
	}
	if cfg.PlanPreset != "" && PlanPresetByID(cfg.PlanPreset) == nil {
		return fmt.Errorf("plan_preset: unknown preset %q", cfg.PlanPreset)
	}
	if cfg.AffinityTTLSeconds != "" {
		if _, ok := numIn(cfg.AffinityTTLSeconds, int(MinAffinityTTL/time.Second), int(MaxAffinityTTL/time.Second)); !ok {
			return fmt.Errorf("affinity_ttl_seconds must be within [%d, %d] seconds (got %s)", int(MinAffinityTTL/time.Second), int(MaxAffinityTTL/time.Second), cfg.AffinityTTLSeconds.String())
		}
	}
	if cfg.PoolMaxSwitches != "" {
		v, ok := numIn(cfg.PoolMaxSwitches, MinPoolMaxSwitches, MaxPoolMaxSwitches)
		if !ok || v != math.Trunc(v) {
			return fmt.Errorf("pool_max_switches must be an integer within [%d, %d] (got %s)", MinPoolMaxSwitches, MaxPoolMaxSwitches, cfg.PoolMaxSwitches.String())
		}
	}
	if cfg.WildcardEnabled && !cfg.PlanMode {
		return fmt.Errorf("wildcard_enabled requires plan_mode: wildcard passthrough is only available to a plan pool provider")
	}
	if len(cfg.WildcardAllowlist) > MaxWildcardAllowlist {
		return fmt.Errorf("wildcard_allowlist: at most %d entries", MaxWildcardAllowlist)
	}
	for _, e := range cfg.WildcardAllowlist {
		if !validModelPatternEntry(e, true) {
			return fmt.Errorf("wildcard_allowlist: %q is not a model name or a \"prefix*\" pattern", e)
		}
	}
	if len(cfg.CatalogModels) > MaxCatalogModels {
		return fmt.Errorf("catalog_models: at most %d entries", MaxCatalogModels)
	}
	for _, e := range cfg.CatalogModels {
		if !validModelPatternEntry(e, false) {
			return fmt.Errorf("catalog_models: %q is not a concrete model name", e)
		}
	}
	if len(cfg.CustomQuotaPatterns) > MaxCustomQuotaPatterns {
		return fmt.Errorf("custom_quota_patterns: at most %d rules", MaxCustomQuotaPatterns)
	}
	for i := range cfg.CustomQuotaPatterns {
		p := &cfg.CustomQuotaPatterns[i]
		if !p.Class.valid() {
			return fmt.Errorf("custom_quota_patterns[%d]: unknown class %q", i, p.Class)
		}
		switch p.MatchField {
		case MatchStatus, MatchCode, MatchType, MatchMessage:
		default:
			return fmt.Errorf("custom_quota_patterns[%d]: match_field must be one of status, code, type, message (got %q)", i, p.MatchField)
		}
		if p.Pattern == "" || len(p.Pattern) > MaxQuotaPatternLen {
			return fmt.Errorf("custom_quota_patterns[%d]: pattern must be 1-%d characters", i, MaxQuotaPatternLen)
		}
		if err := p.compile(); err != nil {
			return fmt.Errorf("custom_quota_patterns[%d]: invalid regex %q: %v", i, p.Pattern, err)
		}
	}
	return nil
}

// validModelPatternEntry accepts a model name (optionally ending in a single
// "*" when allowStar), bounded in length and free of whitespace and control
// characters. Delimiters vendors do use in model names (":", "/") stay legal.
func validModelPatternEntry(s string, allowStar bool) bool {
	if s == "" || len(s) > maxPlanListModelName {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return false
		}
	}
	stars := strings.Count(s, "*")
	if stars == 0 {
		return true
	}
	return allowStar && stars == 1 && strings.HasSuffix(s, "*") && len(s) > 1
}

// ParsePlanConfig is the read half: defaults for every unset key, and for
// every key whose value is invalid (a row written before validation existed,
// or edited by hand) — with a warning, never silently. A config that fails to
// decode as a whole degrades to "no plan pool", which is the legacy
// single-key behavior.
func ParsePlanConfig(extraConfig []byte) *PlanConfig {
	cfg := &PlanConfig{AffinityTTL: DefaultAffinityTTL}
	raw, notObject, err := decodePlanConfig(extraConfig)
	if notObject {
		return cfg
	}
	if err != nil {
		slog.Warn("ignoring invalid plan config in provider extra_config", "error", err)
		return cfg
	}
	cfg.PlanMode = raw.PlanMode
	cfg.PlanPreset = raw.PlanPreset
	if v, ok := numIn(raw.AffinityTTLSeconds, int(MinAffinityTTL/time.Second), int(MaxAffinityTTL/time.Second)); ok {
		cfg.AffinityTTL = time.Duration(v) * time.Second
	} else if raw.AffinityTTLSeconds != "" {
		slog.Warn("ignoring invalid affinity_ttl_seconds, using default", "value", raw.AffinityTTLSeconds.String())
	}
	if v, ok := numIn(raw.PoolMaxSwitches, MinPoolMaxSwitches, MaxPoolMaxSwitches); ok && v == math.Trunc(v) {
		cfg.PoolMaxSwitches = int(v)
	} else if raw.PoolMaxSwitches != "" {
		slog.Warn("ignoring invalid pool_max_switches, using default", "value", raw.PoolMaxSwitches.String())
	}
	if raw.WildcardEnabled && !raw.PlanMode {
		slog.Warn("wildcard_enabled without plan_mode ignored")
	}
	cfg.WildcardEnabled = raw.WildcardEnabled && raw.PlanMode
	cfg.WildcardAllowlist = dedupeModelEntries(raw.WildcardAllowlist, true, "wildcard_allowlist")
	cfg.CatalogModels = dedupeModelEntries(raw.CatalogModels, false, "catalog_models")
	for i := range raw.CustomQuotaPatterns {
		p := raw.CustomQuotaPatterns[i]
		if !p.Class.valid() || p.compile() != nil || (p.MatchField != MatchStatus && p.MatchField != MatchCode && p.MatchField != MatchType && p.MatchField != MatchMessage) {
			slog.Warn("ignoring invalid custom quota pattern", "class", p.Class, "match_field", p.MatchField, "pattern", p.Pattern)
			continue
		}
		cfg.CustomQuotaPatterns = append(cfg.CustomQuotaPatterns, p)
	}
	return cfg
}

func dedupeModelEntries(in []string, allowStar bool, key string) []string {
	var out []string
	seen := make(map[string]bool, len(in))
	for _, e := range in {
		if !validModelPatternEntry(e, allowStar) {
			slog.Warn("ignoring invalid model list entry", "key", key, "value", e)
			continue
		}
		if seen[e] {
			continue
		}
		seen[e] = true
		out = append(out, e)
	}
	return out
}

// PlanEnabled reports whether the provider row opts into the plan pool.
func PlanEnabled(extraConfig []byte) bool {
	return ParsePlanConfig(extraConfig).PlanMode
}

// AccountHealthKeySep separates the provider name from the account id in a
// pool account's circuit key.
const AccountHealthKeySep = "#acc:"

// AccountHealthKey is the circuit name of one pool account: the provider's
// name plus "#acc:<id>". HealthTracker takes it for an ordinary provider
// name, so account circuits need no change to the tracker, and a pool
// account's failures never open the provider-level circuit its siblings share
// (design §8.3). The account+model circuit is this key plus "|<model>".
func AccountHealthKey(providerName string, accountID int64) string {
	return providerName + AccountHealthKeySep + strconv.FormatInt(accountID, 10)
}

// ParseAccountHealthKey splits a key built by AccountHealthKey, with or
// without the "|<model>" suffix the tracker appends for the account+model
// circuit. ok is false for a plain provider name.
func ParseAccountHealthKey(key string) (providerName string, accountID int64, ok bool) {
	if i := strings.LastIndex(key, "|"); i >= 0 {
		key = key[:i]
	}
	i := strings.Index(key, AccountHealthKeySep)
	if i < 0 {
		return "", 0, false
	}
	id, err := strconv.ParseInt(key[i+len(AccountHealthKeySep):], 10, 64)
	if err != nil || id <= 0 {
		return "", 0, false
	}
	return key[:i], id, true
}
