package model

import (
	"time"

	"gorm.io/datatypes"
)

// BillingStatement is one month's bill for one organization (migration
// 000137): the totals are summed from usage_logs when it is generated and
// then frozen — rows that arrive later do not change it. OrgID 0 is the usage
// without an organization (a single-tenant instance); in an enterprise
// deployment every organization bills its own.
type BillingStatement struct {
	ID            int64     `gorm:"primaryKey" json:"id"`
	OrgID         int64     `gorm:"not null;default:0" json:"org_id"`
	Period        string    `gorm:"size:7;not null" json:"period"` // YYYY-MM in Timezone
	Status        string    `gorm:"size:16;not null;default:draft" json:"status"`
	Currency      string    `gorm:"size:3;not null;default:CNY" json:"currency"`
	Timezone      string    `gorm:"size:64;not null;default:UTC" json:"timezone"`
	StartedAt     time.Time `gorm:"not null" json:"started_at"`
	EndedAt       time.Time `gorm:"not null" json:"ended_at"`
	RowCount      int64     `gorm:"not null;default:0" json:"row_count"`
	Requests      int64     `gorm:"not null;default:0" json:"requests"`
	ErrorRequests int64     `gorm:"not null;default:0" json:"error_requests"`
	InputTokens   int64     `gorm:"not null;default:0" json:"input_tokens"`
	OutputTokens  int64     `gorm:"not null;default:0" json:"output_tokens"`
	UpstreamCost  float64   `gorm:"type:decimal(16,8);not null;default:0" json:"upstream_cost"`
	BillableCost  float64   `gorm:"type:decimal(16,8);not null;default:0" json:"billable_cost"`
	// Lines is the breakdown, one group per dimension (see StatementLine).
	Lines       datatypes.JSON `gorm:"default:'[]'" json:"lines"`
	GeneratedAt time.Time      `gorm:"not null" json:"generated_at"`
	GeneratedBy int64          `gorm:"not null;default:0" json:"generated_by"`
	ConfirmedAt *time.Time     `json:"confirmed_at,omitempty"`
	ConfirmedBy *int64         `json:"confirmed_by,omitempty"`
	VoidedAt    *time.Time     `json:"voided_at,omitempty"`
	VoidedBy    *int64         `json:"voided_by,omitempty"`
	CreatedAt   time.Time      `gorm:"not null" json:"created_at"`
	UpdatedAt   time.Time      `gorm:"not null" json:"updated_at"`
}

func (BillingStatement) TableName() string { return "billing_statements" }

const (
	StatementDraft     = "draft"
	StatementConfirmed = "confirmed"
	StatementVoid      = "void"
)

// StatementLine is one line of a statement's breakdown. Dimension is the
// grouping (team | project | cost_center | model | provider); KeyID is the
// row's id, 0 for the unattributed group and for models, which are keyed by
// name. Name is resolved when the statement is generated and frozen with it,
// so a later rename does not rewrite history.
type StatementLine struct {
	Dimension    string  `json:"dimension"`
	KeyID        int64   `json:"key_id"`
	Name         string  `json:"name"`
	Requests     int64   `json:"requests"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	UpstreamCost float64 `json:"upstream_cost"`
	BillableCost float64 `json:"billable_cost"`
}

// UpstreamBillImport is one imported supplier bill (migration 000137). The
// comparison totals live here, the per-line outcome in UpstreamBillLine.
// ProviderID is nil for a platform-wide bill; such a bill is compared with
// every local row of the window that carries an upstream request id.
type UpstreamBillImport struct {
	ID                 int64      `gorm:"primaryKey" json:"id"`
	OrgID              int64      `gorm:"not null;default:0" json:"org_id"`
	ProviderID         *int64     `json:"provider_id,omitempty"`
	PeriodLabel        string     `gorm:"size:32;not null;default:''" json:"period_label"`
	FileName           string     `gorm:"size:255;not null" json:"file_name"`
	Currency           string     `gorm:"size:3;not null;default:CNY" json:"currency"`
	RowCount           int        `gorm:"not null;default:0" json:"row_count"`
	ParsedCount        int        `gorm:"not null;default:0" json:"parsed_count"`
	SkippedCount       int        `gorm:"not null;default:0" json:"skipped_count"`
	DateFrom           *time.Time `json:"date_from,omitempty"`
	DateTo             *time.Time `json:"date_to,omitempty"`
	BillRequests       int64      `gorm:"not null;default:0" json:"bill_requests"`
	BillInputTokens    int64      `gorm:"not null;default:0" json:"bill_input_tokens"`
	BillOutputTokens   int64      `gorm:"not null;default:0" json:"bill_output_tokens"`
	BillCost           float64    `gorm:"type:decimal(16,8);not null;default:0" json:"bill_cost"`
	LocalRequests      int64      `gorm:"not null;default:0" json:"local_requests"`
	LocalCost          float64    `gorm:"type:decimal(16,8);not null;default:0" json:"local_cost"`
	MatchedCount       int        `gorm:"not null;default:0" json:"matched_count"`
	MatchedCost        float64    `gorm:"type:decimal(16,8);not null;default:0" json:"matched_cost"`
	TokenMismatchCount int        `gorm:"not null;default:0" json:"token_mismatch_count"`
	CostMismatchCount  int        `gorm:"not null;default:0" json:"cost_mismatch_count"`
	CostDiff           float64    `gorm:"type:decimal(16,8);not null;default:0" json:"cost_diff"`
	OnlyBillCount      int        `gorm:"not null;default:0" json:"only_bill_count"`
	OnlyBillCost       float64    `gorm:"type:decimal(16,8);not null;default:0" json:"only_bill_cost"`
	OnlyLocalCount     int64      `gorm:"not null;default:0" json:"only_local_count"`
	OnlyLocalCost      float64    `gorm:"type:decimal(16,8);not null;default:0" json:"only_local_cost"`
	// ToleranceBP is the cost tolerance in basis points (100 = 1%). Amounts
	// are only compared when the bill's currency is the platform's
	// (AmountCompared); tokens always are.
	ToleranceBP    int        `gorm:"not null;default:100" json:"tolerance_bp"`
	AmountCompared bool       `gorm:"not null;default:false" json:"amount_compared"`
	Status         string     `gorm:"size:16;not null;default:parsed" json:"status"`
	Error          string     `gorm:"size:512;not null;default:''" json:"error"`
	ImportedBy     int64      `gorm:"not null;default:0" json:"imported_by"`
	ImportedAt     time.Time  `gorm:"not null" json:"imported_at"`
	ComparedAt     *time.Time `json:"compared_at,omitempty"`
}

func (UpstreamBillImport) TableName() string { return "upstream_bill_imports" }

// UpstreamBillLine is one parsed row of a supplier bill with how it fared
// against the local ledger. usage_log_id is the matched row for the matched /
// mismatch statuses, nil otherwise.
type UpstreamBillLine struct {
	ID                int64      `gorm:"primaryKey" json:"id"`
	ImportID          int64      `gorm:"not null;index:idx_upstream_bill_lines_import,priority:1" json:"import_id"`
	LineNo            int        `gorm:"not null" json:"line_no"`
	UpstreamRequestID string     `gorm:"size:128;not null;default:''" json:"upstream_request_id"`
	Model             string     `gorm:"size:255;not null;default:''" json:"model"`
	UsageAt           *time.Time `json:"usage_at,omitempty"`
	InputTokens       int64      `gorm:"not null;default:0" json:"input_tokens"`
	OutputTokens      int64      `gorm:"not null;default:0" json:"output_tokens"`
	Cost              float64    `gorm:"type:decimal(16,8);not null;default:0" json:"cost"`
	// pending while the comparison runs, then one of: matched,
	// token_mismatch, cost_mismatch, only_bill, no_request_id, skipped.
	MatchStatus       string  `gorm:"size:24;not null;default:pending;index:idx_upstream_bill_lines_import,priority:2" json:"match_status"`
	UsageLogID        *int64  `json:"usage_log_id,omitempty"`
	LocalInputTokens  int64   `gorm:"not null;default:0" json:"local_input_tokens"`
	LocalOutputTokens int64   `gorm:"not null;default:0" json:"local_output_tokens"`
	LocalCost         float64 `gorm:"type:decimal(16,8);not null;default:0" json:"local_cost"`
}

func (UpstreamBillLine) TableName() string { return "upstream_bill_lines" }
