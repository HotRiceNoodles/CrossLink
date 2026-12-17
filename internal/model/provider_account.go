package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// Account statuses (provider_accounts.status).
const (
	ProviderAccountDisabled int16 = 0
	ProviderAccountActive   int16 = 1
)

// ProviderAccount is one upstream credential inside a provider's plan pool
// (docs/design/coding-token-plan-pool.md §4): several Coding/Token Plan
// subscriptions behind one provider row. The pool shares the provider's
// base_url and adapter; each account brings its own key, weight and quota
// state. APIKey holds an enc:// enc2:// or env:// reference, never plaintext
// in a configured deployment.
type ProviderAccount struct {
	ID int64 `gorm:"primaryKey" json:"id"`
	// (provider_id, name) is unique across soft-deleted rows too — the same
	// name as migration 000123, so an AutoMigrate-built database enforces
	// what production does.
	ProviderID     int64          `gorm:"not null;index;uniqueIndex:idx_provider_accounts_provider_name" json:"provider_id"`
	Name           string         `gorm:"size:64;not null;uniqueIndex:idx_provider_accounts_provider_name" json:"name"`
	APIKey         string         `gorm:"not null" json:"-"`
	KeyPrefix      string         `gorm:"size:24;not null;default:''" json:"key_prefix"`
	KeyFingerprint string         `gorm:"size:64;not null;default:''" json:"-"`
	Weight         int            `gorm:"not null;default:100" json:"weight"`
	Priority       int            `gorm:"not null;default:1" json:"priority"`
	Status         int16          `gorm:"not null;default:1" json:"status"`
	PlanTier       string         `gorm:"size:32;not null;default:''" json:"plan_tier"`
	QuotaConfig    datatypes.JSON `gorm:"not null" json:"quota_config"`
	ExtraHeaders   datatypes.JSON `gorm:"not null" json:"extra_headers"`
	CooldownUntil  *time.Time     `json:"cooldown_until,omitempty"`
	CooldownReason string         `gorm:"size:64;not null;default:''" json:"cooldown_reason,omitempty"`
	CooldownDetail string         `gorm:"type:text;not null;default:''" json:"cooldown_detail,omitempty"`
	LastUsedAt     *time.Time     `json:"last_used_at,omitempty"`
	// Reserved keeps the account out of the shared pool: only the subjects it
	// is allocated to may use it (000140).
	Reserved            bool `gorm:"not null;default:false" json:"reserved"`
	CredentialLifecycle `gorm:"embedded"`
	CreatedAt           time.Time      `gorm:"not null" json:"created_at"`
	UpdatedAt           time.Time      `gorm:"not null" json:"updated_at"`
	DeletedAt           gorm.DeletedAt `gorm:"index" json:"-"`
}

func (ProviderAccount) TableName() string { return "provider_accounts" }

// MaxAccountNameRunes is the longest name an account may be stored under.
// The column holds 64 characters, and a delete appends the tombstone
// "#del#<id>" (up to 24 more) so the name can be reused: a longer name would
// make that rename overflow the column.
const MaxAccountNameRunes = 40

// ValidAccountName reports whether name fits the column with the tombstone
// suffix left over. The width is in characters on every dialect.
func ValidAccountName(name string) bool {
	return name != "" && utf8.RuneCountInString(name) <= MaxAccountNameRunes
}

// Weekly accounting modes (AccountQuotaConfig.WeeklyMode).
const (
	WeeklyModeRolling7d    = "rolling_7d"
	WeeklyModeCalendarWeek = "calendar_week"
)

// Cooldown defaults applied when the upstream's limit error carries no reset
// hint. Short on purpose: an early half-open probe costs one request, while a
// too-long default would idle a healthy account.
const (
	DefaultCooldown5h      = 30 * time.Minute
	DefaultCooldownWeekly  = 12 * time.Hour
	DefaultCooldownMonthly = 24 * time.Hour

	// AuthInvalidCooldown parks an account whose credential the upstream
	// refused: long enough to stop hammering a dead key, short enough that a
	// rotated key is picked up within the half hour.
	AuthInvalidCooldown = 30 * time.Minute

	DefaultSoftThreshold = 0.90
)

// AccountCooldownRecord is an account whose persisted cooldown is still live,
// with its provider's name. Class is the quota class the cooldown was
// recorded under (provider.QuotaClass as a plain string: model sits below
// provider).
type AccountCooldownRecord struct {
	ProviderName string
	AccountID    int64
	Until        time.Time
	Class        string
	Detail       string
}

// AccountQuotaConfig is the optional local usage accounting stored in
// quota_config. Every zero value means "not tracked" — the account then
// relies on upstream errors alone. Values are request/token counts.
type AccountQuotaConfig struct {
	Limit5hRequests      int64   `json:"limit_5h_requests,omitempty"`
	Limit5hTokens        int64   `json:"limit_5h_tokens,omitempty"`
	LimitWeeklyRequests  int64   `json:"limit_weekly_requests,omitempty"`
	LimitWeeklyTokens    int64   `json:"limit_weekly_tokens,omitempty"`
	LimitMonthlyRequests int64   `json:"limit_monthly_requests,omitempty"`
	LimitMonthlyTokens   int64   `json:"limit_monthly_tokens,omitempty"`
	SoftThreshold        float64 `json:"soft_threshold,omitempty"`
	WeeklyMode           string  `json:"weekly_mode,omitempty"`
	Cooldown5hMinutes    int     `json:"cooldown_5h_minutes,omitempty"`
	CooldownWeeklyHours  int     `json:"cooldown_weekly_hours,omitempty"`
	CooldownMonthlyHours int     `json:"cooldown_monthly_hours,omitempty"`
	// MonthlyFee is bookkeeping only (ROI on the pool overview); it never
	// affects routing.
	MonthlyFee float64 `json:"monthly_fee,omitempty"`
}

var ErrQuotaConfigInvalid = errors.New("invalid quota_config")

// ParseAccountQuotaConfig decodes quota_config, validates it and fills the
// defaults. An empty document yields the zero config (nothing tracked).
func ParseAccountQuotaConfig(raw []byte) (AccountQuotaConfig, error) {
	var c AccountQuotaConfig
	if len(raw) == 0 {
		return c, nil
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, fmt.Errorf("%w: must be a JSON object of numbers and strings", ErrQuotaConfigInvalid)
	}
	if err := c.Validate(); err != nil {
		return c, err
	}
	return c.WithDefaults(), nil
}

// Validate rejects values that would break accounting or park an account.
func (c AccountQuotaConfig) Validate() error {
	limits := []int64{
		c.Limit5hRequests, c.Limit5hTokens,
		c.LimitWeeklyRequests, c.LimitWeeklyTokens,
		c.LimitMonthlyRequests, c.LimitMonthlyTokens,
	}
	for _, l := range limits {
		if l < 0 {
			return fmt.Errorf("%w: limits must not be negative", ErrQuotaConfigInvalid)
		}
	}
	if c.SoftThreshold < 0.5 || c.SoftThreshold > 0.99 {
		if c.SoftThreshold != 0 {
			return fmt.Errorf("%w: soft_threshold must be between 0.5 and 0.99", ErrQuotaConfigInvalid)
		}
	}
	switch c.WeeklyMode {
	case "", WeeklyModeRolling7d, WeeklyModeCalendarWeek:
	default:
		return fmt.Errorf("%w: weekly_mode must be %q or %q", ErrQuotaConfigInvalid, WeeklyModeRolling7d, WeeklyModeCalendarWeek)
	}
	if c.Cooldown5hMinutes < 0 || c.Cooldown5hMinutes > 24*60 {
		return fmt.Errorf("%w: cooldown_5h_minutes must be between 0 and 1440", ErrQuotaConfigInvalid)
	}
	if c.CooldownWeeklyHours < 0 || c.CooldownWeeklyHours > 24*8 {
		return fmt.Errorf("%w: cooldown_weekly_hours must be between 0 and 192", ErrQuotaConfigInvalid)
	}
	if c.CooldownMonthlyHours < 0 || c.CooldownMonthlyHours > 24*32 {
		return fmt.Errorf("%w: cooldown_monthly_hours must be between 0 and 768", ErrQuotaConfigInvalid)
	}
	if c.MonthlyFee < 0 {
		return fmt.Errorf("%w: monthly_fee must not be negative", ErrQuotaConfigInvalid)
	}
	return nil
}

// WithDefaults fills the unset knobs (zero values) with their defaults.
func (c AccountQuotaConfig) WithDefaults() AccountQuotaConfig {
	if c.SoftThreshold == 0 {
		c.SoftThreshold = DefaultSoftThreshold
	}
	if c.WeeklyMode == "" {
		c.WeeklyMode = WeeklyModeRolling7d
	}
	return c
}

// Configured reports whether any window limit is tracked locally.
func (c AccountQuotaConfig) Configured() bool {
	return c.Limit5hRequests > 0 || c.Limit5hTokens > 0 ||
		c.LimitWeeklyRequests > 0 || c.LimitWeeklyTokens > 0 ||
		c.LimitMonthlyRequests > 0 || c.LimitMonthlyTokens > 0
}

// Cooldown5h is the fallback cooldown for an exhausted 5h window.
func (c AccountQuotaConfig) Cooldown5h() time.Duration {
	if c.Cooldown5hMinutes > 0 {
		return time.Duration(c.Cooldown5hMinutes) * time.Minute
	}
	return DefaultCooldown5h
}

// CooldownWeekly is the fallback cooldown for an exhausted weekly window.
func (c AccountQuotaConfig) CooldownWeekly() time.Duration {
	if c.CooldownWeeklyHours > 0 {
		return time.Duration(c.CooldownWeeklyHours) * time.Hour
	}
	return DefaultCooldownWeekly
}

// CooldownMonthly is the fallback cooldown for an exhausted monthly window.
func (c AccountQuotaConfig) CooldownMonthly() time.Duration {
	if c.CooldownMonthlyHours > 0 {
		return time.Duration(c.CooldownMonthlyHours) * time.Hour
	}
	return DefaultCooldownMonthly
}
