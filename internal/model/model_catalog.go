package model

import (
	"time"

	"gorm.io/datatypes"
)

// Model lifecycle values (ModelCatalogEntry.Lifecycle): how the platform
// positions the model, independent of whether it is routable right now
// (that is derived from its mappings).
const (
	CatalogLifecycleBeta       = "beta"
	CatalogLifecycleGA         = "ga"
	CatalogLifecycleDeprecated = "deprecated"
)

// IsCatalogLifecycle reports whether v is a lifecycle value.
func IsCatalogLifecycle(v string) bool {
	return v == CatalogLifecycleBeta || v == CatalogLifecycleGA || v == CatalogLifecycleDeprecated
}

// ModelCatalogEntry is the catalog record of one model name, as the clients
// see it. Keyed by organization: org 0 is the platform-wide entry, an
// organization's own entry takes precedence over it. The rows only describe
// a model; which channels serve it stays on provider_models.
type ModelCatalogEntry struct {
	OrgID        int64  `gorm:"primaryKey"`
	ModelName    string `gorm:"size:128;primaryKey"`
	DisplayName  string `gorm:"size:128;not null;default:''"`
	ModelVersion string `gorm:"size:64;not null;default:''"`
	Description  string `gorm:"type:text;not null;default:''"`
	Lifecycle    string `gorm:"size:16;not null;default:'ga'"`
	// DeprecatedAt is the calendar date (YYYY-MM-DD) the model was or will
	// be retired on; nil while the lifecycle is not deprecated.
	DeprecatedAt *string        `gorm:"type:date"`
	Tags         datatypes.JSON `gorm:"not null;default:'[]'"`
	UpdatedBy    int64          `gorm:"not null;default:0"`
	CreatedAt    time.Time      `gorm:"not null"`
	UpdatedAt    time.Time      `gorm:"not null"`
}

func (ModelCatalogEntry) TableName() string { return "model_catalog" }

// Catalog lifecycle bounds of the editable fields.
const (
	MaxCatalogDisplayName = 128
	MaxCatalogVersion     = 64
	MaxCatalogDescription = 2000
	MaxCatalogTags        = 20
	MaxCatalogTagLength   = 32
)
