package model

import (
	"time"

	"gorm.io/datatypes"
)

// Status values for KeyRequest.Status.
const (
	KeyRequestPending   = "pending"
	KeyRequestApproved  = "approved" // waiting for the applicant to claim
	KeyRequestRejected  = "rejected"
	KeyRequestWithdrawn = "withdrawn"
	KeyRequestClaimed   = "claimed"
	KeyRequestExpired   = "expired" // approved, but not claimed before the deadline
)

// KeyRequest is a console user's ask for a key under a project: for people
// without key:create, who get the key only after an approval and only by
// claiming it themselves. The key is issued at the claim — no plaintext is
// ever stored here.
type KeyRequest struct {
	ID     int64  `gorm:"primaryKey" json:"id"`
	OrgID  int64  `gorm:"not null;index" json:"org_id"`
	Name   string `gorm:"size:128;not null" json:"name"`
	Reason string `gorm:"type:text;not null;default:''" json:"reason"`
	Status string `gorm:"size:16;not null;default:'pending';index" json:"status"`

	ProjectID int64 `gorm:"not null" json:"project_id"`
	// ApplicationID tags the key with an application that already exists;
	// NewApplicationName registers one under the project when approved.
	ApplicationID      *int64         `json:"application_id,omitempty"`
	NewApplicationName string         `gorm:"size:128;not null;default:''" json:"new_application_name"`
	TeamID             *int64         `json:"team_id,omitempty"`
	AllowedModels      datatypes.JSON `json:"allowed_models"`
	MaxBudget          float64        `gorm:"type:decimal(12,4);not null;default:0" json:"max_budget"`
	BudgetPeriod       string         `gorm:"size:16;not null;default:'monthly'" json:"budget_period"`
	ExpiresAt          *time.Time     `json:"expires_at,omitempty"`
	ConcurrencyLimit   int            `gorm:"not null;default:0" json:"concurrency_limit"`

	CreatedBy     int64      `gorm:"not null;index" json:"created_by"`
	ReviewedBy    *int64     `json:"reviewed_by,omitempty"`
	ReviewComment string     `gorm:"type:text;not null;default:''" json:"review_comment"`
	ReviewedAt    *time.Time `json:"reviewed_at,omitempty"`
	// ClaimDeadline bounds how long an approved request can be claimed.
	ClaimDeadline *time.Time `json:"claim_deadline,omitempty"`
	ClaimedAt     *time.Time `json:"claimed_at,omitempty"`
	APIKeyID      *int64     `json:"api_key_id,omitempty"`
	CreatedAt     time.Time  `gorm:"not null" json:"created_at"`
	UpdatedAt     time.Time  `gorm:"not null" json:"updated_at"`
}

func (KeyRequest) TableName() string { return "key_requests" }
