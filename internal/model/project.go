package model

import (
	"time"

	"gorm.io/gorm"
)

// Project groups the work an organization spends model usage on. Keys are
// filed under one (APIKey.ProjectID) so usage can be attributed and budgeted
// per project. The name is unique per organization among undeleted rows
// (migration 000128): it frees up on delete while the row stays to name
// historical usage.
type Project struct {
	ID          int64  `gorm:"primaryKey" json:"id"`
	OrgID       int64  `gorm:"not null;index:idx_projects_org;uniqueIndex:idx_projects_org_name,priority:1,where:deleted_at IS NULL" json:"org_id"`
	TeamID      *int64 `gorm:"index:idx_projects_team,where:team_id IS NOT NULL" json:"team_id"`
	Name        string `gorm:"size:128;not null;uniqueIndex:idx_projects_org_name,priority:2,where:deleted_at IS NULL" json:"name"`
	Description string `gorm:"type:text;not null;default:''" json:"description"`
	Status      int16  `gorm:"not null;default:1" json:"status"`
	// BudgetLimit / BudgetPeriod feed the project-level budget scope: usage
	// of every key filed under the project counts against it.
	BudgetLimit  float64 `gorm:"type:decimal(12,2);not null;default:0" json:"budget_limit"`
	BudgetPeriod string  `gorm:"size:16;not null;default:'monthly'" json:"budget_period"`
	// TokenQuotaLimit caps the tokens (input + output) the project may use in
	// one TokenQuotaPeriod; 0 means no cap. Independent of the money budget.
	TokenQuotaLimit  int64  `gorm:"not null;default:0" json:"token_quota_limit"`
	TokenQuotaPeriod string `gorm:"size:16;not null;default:'monthly'" json:"token_quota_period"`
	// OwnerUserID is the user responsible for the project: a register entry
	// the console shows and nothing more. It takes no part in authorization,
	// attribution or quotas. On write the owner must be an active user of the
	// project's organization; an account disabled or deleted afterwards leaves
	// the id in place, and the list still names it. NULL = no owner named.
	OwnerUserID *int64         `gorm:"index:idx_projects_owner,where:owner_user_id IS NOT NULL" json:"owner_user_id"`
	CreatedByID int64          `gorm:"not null" json:"created_by_id"`
	CreatedAt   time.Time      `gorm:"not null" json:"created_at"`
	UpdatedAt   time.Time      `gorm:"not null" json:"updated_at"`
	DeletedAt   gorm.DeletedAt `json:"-" gorm:"index"`
}

func (Project) TableName() string { return "projects" }
