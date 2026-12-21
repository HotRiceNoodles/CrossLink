package model

import (
	"time"

	"gorm.io/gorm"
)

type Team struct {
	ID           int64   `gorm:"primaryKey" json:"id"`
	Name         string  `gorm:"size:128;uniqueIndex;not null" json:"name"`
	DisplayName  string  `gorm:"size:128;not null" json:"display_name"`
	Description  string  `gorm:"type:text" json:"description"`
	BudgetLimit  float64 `gorm:"type:decimal(12,2);not null;default:0" json:"budget_limit"`
	BudgetPeriod string  `gorm:"size:16;not null;default:'monthly'" json:"budget_period"`
	RPMLimit     int     `gorm:"not null;default:0" json:"rpm_limit"`
	TPMLimit     int     `gorm:"not null;default:0" json:"tpm_limit"`
	Status       int16   `gorm:"not null;default:1" json:"status"`
	OrgID        *int64  `gorm:"index" json:"org_id"`
	// CostCenterID is the accounting unit the team bills to; usage rows
	// record it when they are built (UsageLog.CostCenterID).
	CostCenterID *int64         `gorm:"index" json:"cost_center_id"`
	CreatedByID  int64          `gorm:"not null" json:"created_by_id"`
	CreatedAt    time.Time      `gorm:"not null" json:"created_at"`
	UpdatedAt    time.Time      `gorm:"not null" json:"updated_at"`
	DeletedAt    gorm.DeletedAt `json:"-" gorm:"index"`
	MemberCount  int64          `gorm:"-" json:"member_count"`
}

func (Team) TableName() string { return "teams" }

type TeamMember struct {
	ID        int64          `gorm:"primaryKey" json:"id"`
	TeamID    int64          `gorm:"not null;index" json:"team_id"`
	UserID    int64          `gorm:"not null;index" json:"user_id"`
	Role      string         `gorm:"size:16;not null;default:'member'" json:"role"`
	JoinedAt  time.Time      `gorm:"not null" json:"joined_at"`
	DeletedAt gorm.DeletedAt `json:"-" gorm:"index"`
	Team      Team           `gorm:"foreignKey:TeamID" json:"team,omitempty"`
	User      User           `gorm:"foreignKey:UserID" json:"user,omitempty"`
}

func (TeamMember) TableName() string { return "team_members" }

// BeforeCreate stamps a join left unstamped, as OrgMember does: GORM's own
// stamping is by name (CreatedAt), and does not reach JoinedAt.
func (m *TeamMember) BeforeCreate(_ *gorm.DB) error {
	if m.JoinedAt.IsZero() {
		m.JoinedAt = time.Now().UTC()
	}
	return nil
}
