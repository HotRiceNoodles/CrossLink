package model

import (
	"time"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// BudgetAlert watches one budget target — a team, a key or a project; exactly
// one of the three id columns is set (chk_alert_target). OrgID only records
// the owning organization and is NULL for a platform-created alert.
type BudgetAlert struct {
	ID           int64  `gorm:"primaryKey" json:"id"`
	TeamID       *int64 `gorm:"index" json:"team_id"`
	KeyID        *int64 `gorm:"index" json:"key_id"`
	ProjectID    *int64 `gorm:"index" json:"project_id"`
	OrgID        *int64 `gorm:"index" json:"org_id"`
	ThresholdPct int16  `gorm:"not null" json:"threshold_pct"`
	WebhookURL   string `gorm:"size:512" json:"webhook_url"`
	// Channels is where the alert goes (migration 000138), a JSON array of
	// AlertChannel. Empty + a non-empty WebhookURL is the pre-channels shape
	// and still means one webhook channel; an alert with only mail / IM
	// channels has an empty WebhookURL.
	Channels        datatypes.JSON `gorm:"default:'[]'" json:"channels"`
	LastTriggeredAt *time.Time     `json:"last_triggered_at"`
	CreatedAt       time.Time      `gorm:"not null" json:"created_at"`
	DeletedAt       gorm.DeletedAt `json:"-" gorm:"index"`
}

func (BudgetAlert) TableName() string { return "budget_alerts" }

// AlertChannel is one destination of a budget alert.
//   - webhook: URL (the payload is the budget alert JSON, unchanged)
//   - email:  EmailTo
//   - im:     URL is the bot webhook, IMType one of feishu | dingtalk | wecom
type AlertChannel struct {
	Type    string   `json:"type"`
	URL     string   `json:"url,omitempty"`
	EmailTo []string `json:"email_to,omitempty"`
	IMType  string   `json:"im_type,omitempty"`
}

// ChannelResult is how one channel of a sent alert fared. Target is the
// address with the secret part masked (webhook / IM URLs carry tokens).
type ChannelResult struct {
	Type   string `json:"type"`
	Target string `json:"target"`
	Status string `json:"status"` // sent | failed
	Error  string `json:"error,omitempty"`
}

// BudgetAlertEvent is one firing of a budget alert (migration 000138): the
// numbers at the time, and per channel whether it went out. alert_id is not a
// foreign key on purpose — deleting the rule keeps its history.
type BudgetAlertEvent struct {
	ID           int64          `gorm:"primaryKey" json:"id"`
	AlertID      int64          `gorm:"index:idx_budget_alert_events_alert" json:"alert_id"`
	OrgID        *int64         `json:"org_id,omitempty"`
	Scope        string         `gorm:"size:16;not null" json:"scope"`
	TargetID     int64          `gorm:"not null" json:"target_id"`
	ThresholdPct int16          `gorm:"not null" json:"threshold_pct"`
	Spent        float64        `gorm:"type:decimal(16,8);not null" json:"spent"`
	Budget       float64        `gorm:"type:decimal(16,8);not null" json:"budget"`
	UsagePct     float64        `gorm:"type:decimal(8,2);not null" json:"usage_pct"`
	PeriodType   string         `gorm:"size:16;not null" json:"period_type"`
	PeriodKey    string         `gorm:"size:16;not null" json:"period_key"`
	Level        string         `gorm:"size:16;not null" json:"level"`
	Channels     datatypes.JSON `gorm:"default:'[]'" json:"channels"`
	Status       string         `gorm:"size:16;not null" json:"status"`
	DurationMs   int            `gorm:"not null;default:0" json:"duration_ms"`
	CreatedAt    time.Time      `gorm:"not null;index:idx_budget_alert_events_created" json:"created_at"`
}

func (BudgetAlertEvent) TableName() string { return "budget_alert_events" }

type BudgetSnapshot struct {
	ID         int64     `gorm:"primaryKey" json:"id"`
	OrgID      *int64    `gorm:"index" json:"org_id,omitempty"`
	TargetType string    `gorm:"size:16;not null;uniqueIndex:idx_snapshots_unique" json:"target_type"`
	TargetID   int64     `gorm:"not null;uniqueIndex:idx_snapshots_unique" json:"target_id"`
	PeriodKey  string    `gorm:"size:16;not null;uniqueIndex:idx_snapshots_unique" json:"period_key"`
	Spent      float64   `gorm:"type:decimal(16,8);not null;default:0" json:"spent"`
	Budget     float64   `gorm:"type:decimal(12,4);not null;default:0" json:"budget"`
	CreatedAt  time.Time `gorm:"not null" json:"created_at"`
}

func (BudgetSnapshot) TableName() string { return "budget_snapshots" }
