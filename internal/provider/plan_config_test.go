package provider

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fullPlanExtraConfig = `{
  "plan_mode": true,
  "plan_preset": "bailian_coding",
  "affinity_ttl_seconds": 1800,
  "pool_max_switches": 4,
  "wildcard_enabled": true,
  "wildcard_allowlist": ["qwen3-coder-plus", "glm-*"],
  "catalog_models": ["qwen3-coder-plus", "glm-5"],
  "custom_quota_patterns": [
    {"class": "quota_5h", "match_field": "message", "pattern": "5-hour usage limit"},
    {"class": "auth_invalid", "match_field": "message", "pattern": "account .* deactivated", "regex": true}
  ],
  "http_timeout_seconds": 120
}`

func TestValidatePlanConfig(t *testing.T) {
	assert.NoError(t, ValidatePlanConfig(nil))
	assert.NoError(t, ValidatePlanConfig([]byte(`{}`)))
	assert.NoError(t, ValidatePlanConfig([]byte(fullPlanExtraConfig)))
	assert.NoError(t, ValidatePlanConfig([]byte(`{"plan_mode": false, "wildcard_enabled": false}`)))

	t.Run("non-object extra_config is not this validator's lane", func(t *testing.T) {
		assert.NoError(t, ValidatePlanConfig([]byte(`null`)))
		assert.NoError(t, ValidatePlanConfig([]byte(`"plan_mode"`)))
		assert.NoError(t, ValidatePlanConfig([]byte(`[1]`)))
	})

	t.Run("wrong shapes are rejected, not dropped", func(t *testing.T) {
		for _, bad := range []string{
			`{"plan_mode": "true"}`,
			`{"plan_preset": 7}`,
			`{"affinity_ttl_seconds": "soon"}`,
			`{"pool_max_switches": true}`,
			`{"wildcard_enabled": "yes"}`,
			`{"wildcard_allowlist": "glm-*"}`,
			`{"catalog_models": [1]}`,
			`{"custom_quota_patterns": {"class": "rpm_burst"}}`,
			`{"custom_quota_patterns": [{"class": "rpm_burst", "match_field": "code", "pattern": "1302", "regex": "true"}]}`,
		} {
			err := ValidatePlanConfig([]byte(bad))
			require.Error(t, err, bad)
		}
	})

	t.Run("quoted numbers are tolerated: the admin form seeds defaults as strings", func(t *testing.T) {
		require.NoError(t, ValidatePlanConfig([]byte(`{"affinity_ttl_seconds": "1800", "pool_max_switches": "4"}`)))
		cfg := ParsePlanConfig([]byte(`{"affinity_ttl_seconds": "900", "pool_max_switches": "4"}`))
		assert.Equal(t, 15*time.Minute, cfg.AffinityTTL)
		assert.Equal(t, 4, cfg.PoolMaxSwitches)
	})

	t.Run("values are range-checked", func(t *testing.T) {
		for _, bad := range []string{
			`{"plan_preset": "bailian_codng"}`,
			`{"plan_preset": "Bailian_Coding"}`,
			`{"affinity_ttl_seconds": 59}`,
			`{"affinity_ttl_seconds": 86401}`,
			`{"pool_max_switches": 0}`,
			`{"pool_max_switches": 33}`,
			`{"pool_max_switches": 2.5}`,
			`{"plan_mode": true, "wildcard_allowlist": [""]}`,
			`{"plan_mode": true, "wildcard_allowlist": ["glm**"]}`,
			`{"plan_mode": true, "wildcard_allowlist": ["gl*m"]}`,
			`{"plan_mode": true, "wildcard_allowlist": ["a b"]}`,
			`{"plan_mode": true, "catalog_models": ["glm-*"]}`,
			`{"plan_mode": true, "catalog_models": ["*"]}`,
			`{"custom_quota_patterns": [{"class": "quota_yearly", "match_field": "code", "pattern": "1"}]}`,
			`{"custom_quota_patterns": [{"class": "rpm_burst", "match_field": "body", "pattern": "1"}]}`,
			`{"custom_quota_patterns": [{"class": "rpm_burst", "match_field": "code", "pattern": ""}]}`,
			`{"custom_quota_patterns": [{"class": "rpm_burst", "match_field": "message", "pattern": "(", "regex": true}]}`,
		} {
			err := ValidatePlanConfig([]byte(bad))
			require.Error(t, err, bad)
		}
	})

	t.Run("list length is bounded", func(t *testing.T) {
		many := func(n int) string {
			return "[" + strings.TrimSuffix(strings.Repeat(`"m",`, n), ",") + "]"
		}
		assert.Error(t, ValidatePlanConfig([]byte(`{"plan_mode":true,"wildcard_allowlist":`+many(MaxWildcardAllowlist+1)+`}`)))
		assert.Error(t, ValidatePlanConfig([]byte(`{"plan_mode":true,"catalog_models":`+many(MaxCatalogModels+1)+`}`)))
		rules := strings.TrimSuffix(strings.Repeat(`{"class":"rpm_burst","match_field":"code","pattern":"1"},`, MaxCustomQuotaPatterns+1), ",")
		assert.Error(t, ValidatePlanConfig([]byte(`{"custom_quota_patterns":[`+rules+`]}`)))
	})

	t.Run("wildcard passthrough is a plan-pool feature", func(t *testing.T) {
		err := ValidatePlanConfig([]byte(`{"wildcard_enabled": true}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires plan_mode")
	})

	t.Run("runs on every provider write path", func(t *testing.T) {
		require.Error(t, ValidateCommonExtraConfig("openai_compatible", []byte(`{"plan_preset": "nope"}`)))
		require.NoError(t, ValidateCommonExtraConfig("openai_compatible", []byte(fullPlanExtraConfig)))
	})
}

func TestParsePlanConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cfg := ParsePlanConfig(nil)
		require.NotNil(t, cfg)
		assert.False(t, cfg.PlanMode)
		assert.Equal(t, DefaultAffinityTTL, cfg.AffinityTTL)
		assert.Equal(t, 0, cfg.PoolMaxSwitches, "resolved against the pool size when the pool is expanded")
		assert.False(t, cfg.WildcardEnabled)
		assert.Empty(t, cfg.WildcardAllowlist)
		assert.Empty(t, cfg.CatalogModels)
		assert.Empty(t, cfg.CustomQuotaPatterns)
		assert.False(t, PlanEnabled([]byte(`{"plan_mode": false}`)))
	})

	t.Run("full config", func(t *testing.T) {
		cfg := ParsePlanConfig([]byte(fullPlanExtraConfig))
		assert.True(t, cfg.PlanMode)
		assert.Equal(t, "bailian_coding", cfg.PlanPreset)
		assert.Equal(t, 30*time.Minute, cfg.AffinityTTL)
		assert.Equal(t, 4, cfg.PoolMaxSwitches)
		assert.True(t, cfg.WildcardEnabled)
		assert.Equal(t, []string{"qwen3-coder-plus", "glm-*"}, cfg.WildcardAllowlist)
		assert.Equal(t, []string{"qwen3-coder-plus", "glm-5"}, cfg.CatalogModels)
		require.Len(t, cfg.CustomQuotaPatterns, 2)
		assert.NotNil(t, cfg.CustomQuotaPatterns[1].re, "regex rules are compiled once, at parse")
	})

	t.Run("invalid values fall back to defaults rather than fail the request", func(t *testing.T) {
		cfg := ParsePlanConfig([]byte(`{
			"plan_mode": true, "plan_preset": "typo_preset",
			"affinity_ttl_seconds": 5, "pool_max_switches": 2.5,
			"wildcard_enabled": true,
			"wildcard_allowlist": ["glm-5", "glm-5", "", "gl*m"],
			"catalog_models": ["a", "a"],
			"custom_quota_patterns": [
				{"class": "rpm_burst", "match_field": "code", "pattern": "1302"},
				{"class": "bogus", "match_field": "code", "pattern": "1"},
				{"class": "rpm_burst", "match_field": "body", "pattern": "1"},
				{"class": "rpm_burst", "match_field": "message", "pattern": "(", "regex": true}
			]
		}`))
		assert.True(t, cfg.PlanMode)
		assert.Equal(t, "typo_preset", cfg.PlanPreset, "the read side does not second-guess a persisted id; the classifier just has no rules for it")
		assert.Equal(t, DefaultAffinityTTL, cfg.AffinityTTL)
		assert.Equal(t, 0, cfg.PoolMaxSwitches)
		assert.True(t, cfg.WildcardEnabled)
		assert.Equal(t, []string{"glm-5"}, cfg.WildcardAllowlist)
		assert.Equal(t, []string{"a"}, cfg.CatalogModels)
		require.Len(t, cfg.CustomQuotaPatterns, 1)
		assert.Equal(t, QuotaClassRPMBurst, cfg.CustomQuotaPatterns[0].Class)
	})

	t.Run("a config that fails to decode degrades to no plan pool", func(t *testing.T) {
		cfg := ParsePlanConfig([]byte(`{"plan_mode": "yes", "plan_preset": "kimi_coding"}`))
		assert.False(t, cfg.PlanMode)
		assert.Empty(t, cfg.PlanPreset)
		assert.False(t, ParsePlanConfig([]byte(`[1]`)).PlanMode)
	})

	t.Run("wildcard without plan mode is dropped on read too", func(t *testing.T) {
		cfg := ParsePlanConfig([]byte(`{"wildcard_enabled": true, "catalog_models": ["glm-5"]}`))
		assert.False(t, cfg.WildcardEnabled)
	})
}

func TestQuotaPatternMatches(t *testing.T) {
	pe := &ProviderError{StatusCode: 429, Code: "1308", Type: "rate_limit_error", Message: "已达到 5小时 的使用上限"}

	tests := []struct {
		name    string
		pattern QuotaPattern
		want    bool
	}{
		{"code exact", QuotaPattern{MatchField: MatchCode, Pattern: "1308"}, true},
		{"status", QuotaPattern{MatchField: MatchStatus, Pattern: "429"}, true},
		{"type", QuotaPattern{MatchField: MatchType, Pattern: "rate_limit_error"}, true},
		{"message substring", QuotaPattern{MatchField: MatchMessage, Pattern: "5小时"}, true},
		{"miss", QuotaPattern{MatchField: MatchCode, Pattern: "1302"}, false},
		{"unknown field", QuotaPattern{MatchField: "body", Pattern: "1308"}, false},
		{"regex", QuotaPattern{MatchField: MatchMessage, Pattern: `已达到 \d+\s*小时`, Regex: true}, true},
		{"regex miss", QuotaPattern{MatchField: MatchMessage, Pattern: `^weekly`, Regex: true}, false},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, tt.pattern.Matches(pe), tt.name)
	}

	// Code, type and message compare case-insensitively, the way
	// ruleView.matches does for error_classification_rules.
	volc := &ProviderError{StatusCode: 429, Code: "RateLimitExceeded.EndpointRPMExceeded", Type: "RateLimitExceeded"}
	assert.True(t, QuotaPattern{MatchField: MatchCode, Pattern: "ratelimitexceeded.endpointrpmexceeded"}.Matches(volc))
	assert.True(t, QuotaPattern{MatchField: MatchType, Pattern: "RATELIMITEXCEEDED"}.Matches(volc))
	kimi := &ProviderError{StatusCode: 429, Message: "You've reached your 5-hour usage limit."}
	assert.True(t, QuotaPattern{MatchField: MatchMessage, Pattern: "USAGE LIMIT"}.Matches(kimi))
	assert.False(t, QuotaPattern{MatchField: MatchMessage, Pattern: "weekly quota"}.Matches(kimi))

	// A field that is empty on the error never matches, however lax the pattern.
	bare := &ProviderError{StatusCode: 500}
	assert.False(t, QuotaPattern{MatchField: MatchCode, Pattern: ".*", Regex: true}.Matches(bare))
	assert.False(t, QuotaPattern{MatchField: MatchMessage, Pattern: ""}.Matches(bare))

	// A regex rule built in code (not through ParsePlanConfig) compiles lazily.
	assert.True(t, QuotaPattern{MatchField: MatchCode, Pattern: `20\d\d`, Regex: true}.Matches(&ProviderError{Code: "2056"}))
}

func TestQuotaClassAccountWide(t *testing.T) {
	for _, c := range []QuotaClass{QuotaClass5h, QuotaClassWeekly, QuotaClassMonthly, QuotaClassAuthInvalid} {
		assert.True(t, c.AccountWide(), c)
	}
	for _, c := range []QuotaClass{QuotaClassRPMBurst, QuotaClassModelScoped, ""} {
		assert.False(t, c.AccountWide(), c)
	}
}

func TestPlanPresets(t *testing.T) {
	seen := map[string]bool{}
	// vendor → regions its presets cover.
	regions := map[string]map[string]bool{}
	// vendor → region → the hosts its adapters point at.
	hosts := map[string]map[string]map[string]bool{}
	for i := range PlanPresets {
		p := &PlanPresets[i]
		assert.False(t, seen[p.ID], "duplicate preset id %q", p.ID)
		seen[p.ID] = true
		assert.NotEmpty(t, p.Name)
		assert.NotEmpty(t, p.NameEn)
		assert.Same(t, p, PlanPresetByID(p.ID), "PlanPresetByID must return the table entry")
		for _, a := range p.Adapters {
			assert.NotNil(t, GetAdapterMeta(a.Type), "%s: adapter %q is not registered", p.ID, a.Type)
			assert.False(t, strings.HasSuffix(a.BaseURL, "/"), "%s: adapters TrimRight the base_url; store it without the slash", p.ID)
		}
		switch p.Region {
		case "", PlanRegionCN, PlanRegionIntl:
		default:
			t.Errorf("%s: unknown region %q", p.ID, p.Region)
		}
		if p.Region != "" {
			assert.NotEmpty(t, p.Vendor, "%s: a regional edition names its vendor", p.ID)
			if regions[p.Vendor] == nil {
				regions[p.Vendor] = map[string]bool{}
				hosts[p.Vendor] = map[string]map[string]bool{}
			}
			regions[p.Vendor][p.Region] = true
			if hosts[p.Vendor][p.Region] == nil {
				hosts[p.Vendor][p.Region] = map[string]bool{}
			}
			for _, a := range p.Adapters {
				hosts[p.Vendor][p.Region][a.BaseURL] = true
			}
		}
		tierIDs := map[string]bool{}
		for _, tier := range p.Tiers {
			assert.False(t, tierIDs[tier.ID], "%s: duplicate tier id %q", p.ID, tier.ID)
			tierIDs[tier.ID] = true
			assert.NotEmpty(t, tier.ID, "%s: a tier's id is what plan_tier stores", p.ID)
			assert.LessOrEqual(t, len(tier.ID), 32, "%s: plan_tier holds 32 characters", p.ID)
			assert.NotEmpty(t, tier.Name, "%s: tier %q", p.ID, tier.ID)
			assert.NoError(t, tier.Quota.Validate(), "%s: tier %q", p.ID, tier.ID)
			if tier.Quota.MonthlyFee > 0 {
				assert.NotEmpty(t, p.Currency, "%s: tier %q has a price without a currency", p.ID, tier.ID)
			}
		}
		if p.QuotaTemplate.MonthlyFee > 0 {
			assert.NotEmpty(t, p.Currency, "%s: the template has a price without a currency", p.ID)
		}
		if p.ID == PlanPresetCustom {
			assert.Empty(t, p.Adapters)
			assert.Empty(t, p.Rules)
			continue
		}
		assert.NotEmpty(t, p.Adapters, "%s needs at least one endpoint", p.ID)
		for _, r := range p.Rules {
			assert.True(t, r.Class.valid(), "%s: rule class %q", p.ID, r.Class)
			switch r.MatchField {
			case MatchStatus, MatchCode, MatchType, MatchMessage:
			default:
				t.Errorf("%s: rule field %q", p.ID, r.MatchField)
			}
			assert.NotEmpty(t, r.Pattern, "%s: empty rule pattern", p.ID)
		}
	}
	assert.Nil(t, PlanPresetByID("nope"))

	// The ids stored in providers.extra_config before the regional split:
	// a pool built on any of them keeps its rules.
	for _, id := range []string{"zhipu_coding", "bailian_coding", "bailian_token", "volcengine_coding", "minimax_token", "kimi_coding", "claude_plan"} {
		assert.NotNil(t, PlanPresetByID(id), "preset %q is referenced by existing pools", id)
	}
	// A vendor with regional editions ships both of them, and the two never
	// share an endpoint: a key of one edition is refused by the other.
	for vendor, rs := range regions {
		assert.True(t, rs[PlanRegionCN], "vendor %q has no China edition", vendor)
		assert.True(t, rs[PlanRegionIntl], "vendor %q has no international edition", vendor)
		for base := range hosts[vendor][PlanRegionCN] {
			assert.False(t, hosts[vendor][PlanRegionIntl][base], "vendor %q: %q is listed under both editions", vendor, base)
		}
	}
	assert.Len(t, regions, 5, "the vendors that sell separate editions")
}
