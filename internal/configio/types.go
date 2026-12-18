package configio

import "time"

// BundleVersion is the export format version. Bump when the schema changes;
// Decrypt dispatches by magic, ApplyBundle can branch on this if needed.
// "2" adds nested provider accounts (plan pools). Import does not gate on the
// version: the field is additive, so a "1" reader imports the providers and
// models of a "2" bundle and silently drops the accounts.
const BundleVersion = "2"

// ExportBundle is the plaintext YAML payload encrypted inside a CLCFG file.
type ExportBundle struct {
	Version    string            `yaml:"version"`
	ExportedAt time.Time         `yaml:"exported_at"`
	Providers  []ProviderExport  `yaml:"providers,omitempty"`
	Models     []ModelExport     `yaml:"models,omitempty"`
	ErrorRules []ErrorRuleExport `yaml:"error_rules,omitempty"`
}

// ProviderExport mirrors model.Provider for serialization. OrgID is deliberately
// omitted (stripped on export, set to NULL on import — target instance owns
// org assignment). APIKey and sensitive ExtraConfig fields are resolved
// (decrypted enc://, env:// preserved) by resolveForExport before marshaling.
type ProviderExport struct {
	Name        string         `yaml:"name"`
	DisplayName string         `yaml:"display_name"`
	AdapterType string         `yaml:"adapter_type"`
	BaseURL     string         `yaml:"base_url"`
	APIKey      string         `yaml:"api_key"`
	ExtraConfig map[string]any `yaml:"extra_config,omitempty"`
	Status      int16          `yaml:"status"`
	// The two routing labels (000141 §2.1). Empty = unlabeled, which the yaml
	// omitempty drops — an older reader imports such a bundle unchanged.
	ComputeZone        string `yaml:"compute_zone,omitempty"`
	DataClassification string `yaml:"data_classification,omitempty"`
	// The key's expiry and rotation cadence travel with the provider (000140).
	// The rotation record does not: rotated_at is the import's own moment, and
	// a previous key is never exported.
	ExpiresAt          *time.Time `yaml:"expires_at,omitempty"`
	RotationPeriodDays *int       `yaml:"rotation_period_days,omitempty"`
	// Accounts are the provider's plan-pool accounts (docs/design/
	// coding-token-plan-pool.md §9.5). Nested under their provider so the
	// association survives cross-instance import without a name map.
	Accounts []ProviderAccountExport `yaml:"accounts,omitempty"`
}

// ProviderAccountExport mirrors model.ProviderAccount. APIKey follows the
// provider api_key rule: enc:// is decrypted for the (itself encrypted) CLCFG
// container, env:// references are preserved. Runtime state is NOT exported —
// cooldowns and last_used_at are per-instance, and key_prefix /
// key_fingerprint are recomputed on import.
type ProviderAccountExport struct {
	Name     string `yaml:"name"`
	APIKey   string `yaml:"api_key"`
	Weight   int    `yaml:"weight"`
	Priority int    `yaml:"priority"`
	// Status is nil when the bundle omits it (the account is imported
	// active); an explicit status: 0 keeps a deliberately disabled account
	// disabled across a restore instead of silently re-arming its key.
	Status       *int16            `yaml:"status,omitempty"`
	PlanTier     string            `yaml:"plan_tier,omitempty"`
	QuotaConfig  map[string]any    `yaml:"quota_config,omitempty"`
	ExtraHeaders map[string]string `yaml:"extra_headers,omitempty"`
	// Reserved and the plan's expiry travel with the account (000140). The
	// key's rotation record does not: rotated_at is the import's own moment
	// and a previous key is never exported.
	Reserved           bool       `yaml:"reserved,omitempty"`
	ExpiresAt          *time.Time `yaml:"expires_at,omitempty"`
	RotationPeriodDays *int       `yaml:"rotation_period_days,omitempty"`
}

// ModelExport mirrors model.ProviderModel. ProviderName replaces ProviderID so
// the association survives cross-instance import (ids are not stable across DBs).
type ModelExport struct {
	ProviderName    string  `yaml:"provider_name"`
	ModelName       string  `yaml:"model_name"`
	ProviderModel   string  `yaml:"provider_model"`
	Weight          int     `yaml:"weight"`
	Priority        int     `yaml:"priority"`
	InputPrice      float64 `yaml:"input_price"`
	OutputPrice     float64 `yaml:"output_price"`
	RoutingStrategy string  `yaml:"routing_strategy"`
	Status          int16   `yaml:"status"`
}

// ErrorRuleExport mirrors model.ErrorClassificationRule (global, no org_id).
type ErrorRuleExport struct {
	MatchField     string  `yaml:"match_field"`
	Pattern        string  `yaml:"pattern"`
	Classification string  `yaml:"classification"`
	ProviderType   *string `yaml:"provider_type,omitempty"`
	Scope          string  `yaml:"scope"`
	Priority       int     `yaml:"priority"`
	Enabled        bool    `yaml:"enabled"`
}
