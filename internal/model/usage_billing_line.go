package model

import (
	"time"

	"gorm.io/datatypes"
)

// UsageBillingLine is one metered component of a billing event: a quantity
// at a unit price, on the supplier's side and on the customer's. The lines of
// one event add up to its usage_logs row — the supplier amounts to cost, the
// customer amounts to billable_cost — and say what the totals cannot: which
// quantity was charged at which price (cache reads at a discount, a service
// tier at a premium, images by the piece, speech by the character).
//
// The table is kept for good, and a line carries only the attribution it was
// written with (org, key, model, currency; no foreign keys): the usage rows
// may go when a retention is set, the amounts stay accountable without them.
// See service.BuildBillingLines for how the lines are derived, and
// docs/design/usage-billing-lines.md (commercial repo) for the design.
//
// No gorm default on any column on purpose: a defaulted column breaks GORM's
// multi-row insert on SQLite (repository.UsageLogRepo.insertBatch).
type UsageBillingLine struct {
	// EventID joins the line to its usage_logs row. With LineNo it is the
	// idempotency key: a replay of an already-committed event conflicts on the
	// primary key and is ignored.
	EventID   string    `gorm:"size:36;primaryKey" json:"event_id"`
	LineNo    int16     `gorm:"primaryKey" json:"line_no"`
	CreatedAt time.Time `gorm:"not null;index;index:idx_usage_billing_lines_api_key_created,priority:2;index:idx_usage_billing_lines_org_created,priority:2" json:"created_at"`
	OrgID     int64     `gorm:"not null;index:idx_usage_billing_lines_org_created,priority:1" json:"org_id"`
	APIKeyID  int64     `gorm:"not null;index:idx_usage_billing_lines_api_key_created,priority:1" json:"api_key_id"`
	ModelUsed string    `gorm:"size:128;not null" json:"model_used"`
	Currency  string    `gorm:"size:3;not null" json:"currency"`

	// Meter names what was measured (the BillingMeter* values), Unit what it
	// is counted in: token, image, char, second, video, call.
	Meter    string  `gorm:"size:32;not null" json:"meter"`
	Unit     string  `gorm:"size:16;not null" json:"unit"`
	Quantity float64 `gorm:"type:numeric(20,6);not null" json:"quantity"`

	// SupplierUnitPrice is the price actually applied, per 1000 tokens or per
	// unit: the mapping's price after cache pricing, pricing rules, the
	// service tier and a response-cache HIT multiplier. ListUnitPrice is the
	// same price before any of them — nil where there is no list price
	// (unattributed, a cost the upstream reported whole). CustomerUnitPrice is
	// the supplier's times the key's price multiplier.
	SupplierUnitPrice float64  `gorm:"type:numeric(24,10);not null" json:"supplier_unit_price"`
	ListUnitPrice     *float64 `gorm:"type:numeric(24,10)" json:"list_unit_price,omitempty"`
	CustomerUnitPrice float64  `gorm:"type:numeric(24,10);not null" json:"customer_unit_price"`

	// The amounts, at the precision of usage_logs.cost. Token amounts are the
	// quantity times the unit price per 1000; the others per unit.
	SupplierAmount float64 `gorm:"type:numeric(18,8);not null" json:"supplier_amount"`
	CustomerAmount float64 `gorm:"type:numeric(18,8);not null" json:"customer_amount"`

	// Rules is the usage row's pricing_detail on the lines it applies to
	// (which pricing rules produced the unit price); Attrs is what is specific
	// to the meter: image size and quality, reasoning_tokens on the output
	// line, the type of a builtin tool, estimated for gateway-estimated tokens.
	Rules datatypes.JSON `json:"rules,omitempty"`
	Attrs datatypes.JSON `json:"attrs,omitempty"`
}

func (UsageBillingLine) TableName() string { return "usage_billing_lines" }

// What a UsageBillingLine measured. The values are stored, so they are part
// of the table's contract: add to the list, never rename.
const (
	// BillingMeterInput is the input tokens charged at the plain input price:
	// the request's input less its cache reads and writes (they are subsets of
	// input_tokens and have lines of their own). A token meter, per 1000.
	BillingMeterInput = "input"
	// BillingMeterCacheRead and BillingMeterCacheWrite are upstream prompt-cache
	// reads and writes, the latter at the 5-minute TTL. Token meters, per 1000.
	BillingMeterCacheRead  = "cache_read"
	BillingMeterCacheWrite = "cache_write"
	// BillingMeterCacheWrite1h is the share of the cache writes made with the
	// 1-hour TTL, at its own premium. Token meter, per 1000.
	BillingMeterCacheWrite1h = "cache_write_1h"
	// BillingMeterOutput is the output tokens (reasoning tokens are a part of
	// them and ride in the line's attrs). Token meter, per 1000.
	BillingMeterOutput = "output"
	// BillingMeterBuiltinTool is a builtin tool a Responses request executed,
	// billed per tool type. Unit: call.
	BillingMeterBuiltinTool = "builtin_tool"
	// BillingMeterImage is generated images, by the delivered piece. Unit: image.
	BillingMeterImage = "image"
	// BillingMeterSpeechChar is text-to-speech input, by the character.
	BillingMeterSpeechChar = "speech_char"
	// BillingMeterTranscriptionSecond is transcription input, by the second of
	// audio.
	BillingMeterTranscriptionSecond = "transcription_second"
	// BillingMeterVideo is a generated video, by the piece.
	BillingMeterVideo = "video"
	// BillingMeterUnattributed carries what the other lines do not add up to:
	// quantity 1 at the difference. It is the visible remainder of a cost the
	// rules do not explain yet, never a silent mis-account.
	BillingMeterUnattributed = "unattributed"
)
