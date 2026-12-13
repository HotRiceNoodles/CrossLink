package model

import (
	"time"

	"gorm.io/gorm"
)

// CostCenter is an accounting unit inside an organization. A team belongs to
// at most one (Team.CostCenterID); a usage row records the cost center of its
// key's team. The name is unique per organization among undeleted rows
// (migration 000128): it frees up on delete while the row stays to name
// historical usage.
type CostCenter struct {
	ID          int64          `gorm:"primaryKey" json:"id"`
	OrgID       int64          `gorm:"not null;index:idx_cost_centers_org;uniqueIndex:idx_cost_centers_org_name,priority:1,where:deleted_at IS NULL" json:"org_id"`
	Name        string         `gorm:"size:128;not null;uniqueIndex:idx_cost_centers_org_name,priority:2,where:deleted_at IS NULL" json:"name"`
	Description string         `gorm:"type:text;not null;default:''" json:"description"`
	Status      int16          `gorm:"not null;default:1" json:"status"`
	CreatedByID int64          `gorm:"not null" json:"created_by_id"`
	CreatedAt   time.Time      `gorm:"not null" json:"created_at"`
	UpdatedAt   time.Time      `gorm:"not null" json:"updated_at"`
	DeletedAt   gorm.DeletedAt `json:"-" gorm:"index"`
}

func (CostCenter) TableName() string { return "cost_centers" }
