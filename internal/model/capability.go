package model

import "time"

// Capability is a virtual model alias (e.g. "anyText") that maps to a tiered,
// weighted pool of real model names via CapabilityMember rows.
type Capability struct {
	ID       int64  `gorm:"primaryKey" json:"id"`
	OrgID    int64  `gorm:"not null;default:0;uniqueIndex:idx_capability_org_name,priority:1" json:"org_id"`
	Name     string `gorm:"size:64;not null;uniqueIndex:idx_capability_org_name,priority:2" json:"name"`
	Modality string `gorm:"size:16;not null;default:'text'" json:"modality"`
	Status   int16  `gorm:"not null" json:"status"` // 1=active, 0=disabled (no GORM default tag: the DB column DEFAULT 1 from the migration covers omitted inserts, and omitting the tag lets callers persist Status=0 directly)
	// CrossTierFailover: 1 = once every member of the entry tier has failed,
	// degrade to the next tier (the original quality-ordered behaviour); 0 = stay
	// in the entry tier and fail the request. Same no-default-tag reason as Status.
	CrossTierFailover int16     `gorm:"not null" json:"cross_tier_failover"`
	CreatedAt         time.Time `gorm:"not null" json:"created_at"`
	UpdatedAt         time.Time `gorm:"not null" json:"updated_at"`

	Members []CapabilityMember `gorm:"foreignKey:CapabilityID" json:"members,omitempty"`
}

func (Capability) TableName() string { return "capabilities" }

// CapabilityMember binds one real model_name into a Capability at one tier.
type CapabilityMember struct {
	ID           int64  `gorm:"primaryKey" json:"id"`
	CapabilityID int64  `gorm:"not null;index;index:idx_capability_members_priority,priority:1;uniqueIndex:idx_cm_cap_model,priority:1" json:"capability_id"`
	ModelName    string `gorm:"size:128;not null;uniqueIndex:idx_cm_cap_model,priority:2" json:"model_name"`
	QualityScore int    `gorm:"not null;default:0" json:"quality_score"` // legacy view of Priority for older clients (100 - 10 × tier); routing no longer reads it
	// Priority is the tier, smaller wins. The smallest tier with a resolvable
	// member is the entry pool. Bounded to 0-10 by the admin API.
	Priority int `gorm:"not null;index:idx_capability_members_priority,priority:2" json:"priority"`
	// Weight splits the traffic inside a tier; 0 = backup only, tried after every
	// positive-weight member of the tier. No GORM default tag on purpose (the
	// column DEFAULT is 100): a default tag would make GORM swap a legitimate 0
	// for 100 on insert.
	Weight    int       `gorm:"not null" json:"weight"`
	Status    int16     `gorm:"not null" json:"status"` // 1=active, 0=disabled (see Capability.Status comment)
	CreatedAt time.Time `gorm:"not null" json:"created_at"`
	UpdatedAt time.Time `gorm:"not null" json:"updated_at"`
}

func (CapabilityMember) TableName() string { return "capability_members" }
