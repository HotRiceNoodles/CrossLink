package model

import (
	"time"
)

// Pricing rule kinds (ModelPricingRule.Kind). One table, three rule shapes;
// the columns each kind reads are listed on the fields below.
const (
	PricingKindTimeWindow  = "time_window"
	PricingKindContextTier = "context_tier"
	PricingKindVolumeTier  = "volume_tier"
)

// Volume-tier accumulation periods (ModelPricingRule.Period).
const (
	PricingPeriodDaily   = "daily"
	PricingPeriodWeekly  = "weekly"
	PricingPeriodMonthly = "monthly"
)

// ModelPricingRule is one pricing rule attached to a provider-model mapping
// (the "渠道 × 模型" of the requirement). Evaluation is pure and lives in
// internal/pricing; this struct is only the stored shape.
type ModelPricingRule struct {
	ID              int64  `gorm:"primaryKey" json:"id"`
	ProviderModelID int64  `gorm:"not null;index" json:"provider_model_id"`
	Kind            string `gorm:"size:16;not null" json:"kind"`
	Name            string `gorm:"size:64;not null;default:''" json:"name"`
	// time_window: ISO weekday bitmask (Mon = 1 … Sun = 64), 0 = every day;
	// [StartMinute, EndMinute) — equal = all day, end < start = across
	// midnight with DaysOfWeek marking the start day.
	DaysOfWeek  int16  `gorm:"not null;default:0" json:"days_of_week"`
	StartMinute int16  `gorm:"not null;default:0" json:"start_minute"`
	EndMinute   int16  `gorm:"not null;default:0" json:"end_minute"`
	Timezone    string `gorm:"size:64;not null;default:''" json:"timezone"`
	// EffectiveFrom / EffectiveTo are calendar dates (YYYY-MM-DD) in Timezone,
	// both inclusive. nil = open ended.
	EffectiveFrom *string `gorm:"type:date" json:"effective_from,omitempty"`
	EffectiveTo   *string `gorm:"type:date" json:"effective_to,omitempty"`
	// context_tier / volume_tier: the tier is [MinTokens, MaxTokens); nil
	// MaxTokens = unbounded. Period is the volume_tier accumulation period.
	Period           string   `gorm:"size:16;not null;default:''" json:"period"`
	MinTokens        int64    `gorm:"not null;default:0" json:"min_tokens"`
	MaxTokens        *int64   `json:"max_tokens,omitempty"`
	InputPrice       *float64 `gorm:"type:decimal(10,6)" json:"input_price,omitempty"`
	OutputPrice      *float64 `gorm:"type:decimal(10,6)" json:"output_price,omitempty"`
	InputMultiplier  *float64 `gorm:"type:decimal(8,4)" json:"input_multiplier,omitempty"`
	OutputMultiplier *float64 `gorm:"type:decimal(8,4)" json:"output_multiplier,omitempty"`
	// Status: 1 = enabled, 0 = disabled. Disabled rules are never evaluated.
	// No gorm default on purpose: a rule created disabled must be written
	// as 0, not fall back to the column default of 1 (the admin API always
	// sets it).
	Status    int16     `gorm:"not null" json:"status"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (ModelPricingRule) TableName() string { return "model_pricing_rules" }

// DayOnly keeps the calendar day of a DATE column's value. PostgreSQL hands
// a date back as YYYY-MM-DD; a driver that parses dates (sqlite in tests)
// hands back a timestamp. nil stays nil.
func DayOnly(s *string) *string {
	if s == nil || len(*s) <= 10 {
		return s
	}
	day := (*s)[:10]
	if _, err := time.Parse("2006-01-02", day); err != nil {
		return s
	}
	return &day
}
