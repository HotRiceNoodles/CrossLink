package model

import "time"

// Allocation scopes (provider_account_allocations.scope).
const (
	AllocationScopeOrg     = "org"
	AllocationScopeTeam    = "team"
	AllocationScopeProject = "project"
)

// ValidAllocationScope reports whether s names a subject an account can be
// allocated to.
func ValidAllocationScope(s string) bool {
	return s == AllocationScopeOrg || s == AllocationScopeTeam || s == AllocationScopeProject
}

// ProviderAccountAllocation assigns one pool account — one Token Plan — to one
// subject: an organization, a team or a project (migration 000140). The
// allocation is what makes the account "directed": a caller that matches it
// gets the account ahead of the shared pool, and a reserved account serves
// nobody else. The monthly limits are that subject's share of the pack,
// counted per UTC calendar month; 0 leaves the dimension unlimited. A caller
// over its limit loses this account, not the request: the pool's other
// accounts and then the overflow path take over.
//
// Rows are deleted outright; the audit log keeps who allocated what.
type ProviderAccountAllocation struct {
	ID        int64  `gorm:"primaryKey" json:"id"`
	AccountID int64  `gorm:"not null;uniqueIndex:provider_account_allocations_unique" json:"account_id"`
	Scope     string `gorm:"size:16;not null;uniqueIndex:provider_account_allocations_unique" json:"scope"`
	TargetID  int64  `gorm:"not null;uniqueIndex:provider_account_allocations_unique;index:idx_provider_account_allocations_target" json:"target_id"`
	// LimitMonthlyRequests / LimitMonthlyTokens bound what the subject may use
	// of this account in the current month.
	LimitMonthlyRequests int64     `gorm:"not null;default:0" json:"limit_monthly_requests"`
	LimitMonthlyTokens   int64     `gorm:"not null;default:0" json:"limit_monthly_tokens"`
	CreatedBy            string    `gorm:"size:64;not null;default:''" json:"created_by"`
	CreatedAt            time.Time `gorm:"not null" json:"created_at"`
	UpdatedAt            time.Time `gorm:"not null" json:"updated_at"`
}

func (ProviderAccountAllocation) TableName() string { return "provider_account_allocations" }

// Matches reports whether an allocation covers the caller, and how specific
// that coverage is: a project allocation outranks a team one, which outranks
// an organization-wide one. 0 = no match.
func (a ProviderAccountAllocation) Matches(caller CallerScope) int {
	switch a.Scope {
	case AllocationScopeProject:
		if caller.ProjectID > 0 && a.TargetID == caller.ProjectID {
			return 3
		}
	case AllocationScopeTeam:
		if caller.TeamID > 0 && a.TargetID == caller.TeamID {
			return 2
		}
	case AllocationScopeOrg:
		if caller.OrgID > 0 && a.TargetID == caller.OrgID {
			return 1
		}
	}
	return 0
}

// Exhausted reports whether the subject has spent its share of the account for
// the month the usage was counted in.
func (a ProviderAccountAllocation) Exhausted(usage AllocationUsage) bool {
	if a.LimitMonthlyRequests > 0 && usage.Requests >= a.LimitMonthlyRequests {
		return true
	}
	return a.LimitMonthlyTokens > 0 && usage.Tokens >= a.LimitMonthlyTokens
}

// AllocationUsage is what one subject spent inside one account in the current
// UTC calendar month.
type AllocationUsage struct {
	Requests int64
	Tokens   int64
}
