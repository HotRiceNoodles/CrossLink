package model

import (
	"time"

	"gorm.io/gorm"
)

// Application is one AI application registered under a project. A key may be
// tagged with one (APIKey.ApplicationID); it then belongs to the
// application's project. The name is unique per project among undeleted rows
// (migration 000128): it frees up on delete while the row stays to name
// historical usage.
type Application struct {
	ID          int64          `gorm:"primaryKey" json:"id"`
	OrgID       int64          `gorm:"not null;index:idx_applications_org,priority:1" json:"org_id"`
	ProjectID   int64          `gorm:"not null;index:idx_applications_project;uniqueIndex:idx_applications_project_name,priority:1,where:deleted_at IS NULL" json:"project_id"`
	Name        string         `gorm:"size:128;not null;uniqueIndex:idx_applications_project_name,priority:2,where:deleted_at IS NULL" json:"name"`
	Description string         `gorm:"type:text;not null;default:''" json:"description"`
	Status      int16          `gorm:"not null;default:1" json:"status"`
	CreatedByID int64          `gorm:"not null" json:"created_by_id"`
	CreatedAt   time.Time      `gorm:"not null" json:"created_at"`
	UpdatedAt   time.Time      `gorm:"not null" json:"updated_at"`
	DeletedAt   gorm.DeletedAt `json:"-" gorm:"index"`
}

func (Application) TableName() string { return "applications" }
