package service

import "github.com/crosslink/internal/model"

// Attribution is who and what a usage row is charged to: the person behind
// the key (its holder, or the signed-in caller when the request carries one),
// the project and application the key is filed under, and the cost center of
// the key's team. It is read once per request and copied onto every usage
// row that request produces, so a later key transfer or cost-center change
// moves later rows only. A zero field means no such owner.
type Attribution struct {
	UserID        int64
	ProjectID     int64
	ApplicationID int64
	CostCenterID  int64
}

// AttributionOf applies the attribution rule to the rows a request was made
// with. Either row may be nil: a playground call is signed in and carries no
// key, and a key without a team has no team row to bill to.
func AttributionOf(key *model.APIKey, team *model.Team, signedInUserID int64) Attribution {
	var a Attribution
	a.UserID = signedInUserID
	if key == nil {
		return a
	}
	if a.UserID == 0 && key.CreatedByID != nil {
		a.UserID = *key.CreatedByID
	}
	if key.ProjectID != nil {
		a.ProjectID = *key.ProjectID
	}
	if key.ApplicationID != nil {
		a.ApplicationID = *key.ApplicationID
	}
	if team != nil && team.CostCenterID != nil {
		a.CostCenterID = *team.CostCenterID
	}
	return a
}

// ApplyTo copies the attribution onto a usage entry and returns the entry, so
// it can wrap a literal at the call site.
func (a Attribution) ApplyTo(entry *UsageEntry) *UsageEntry {
	entry.UserID = a.UserID
	entry.ProjectID = a.ProjectID
	entry.ApplicationID = a.ApplicationID
	entry.CostCenterID = a.CostCenterID
	return entry
}

// attributionID returns nil for 0 so the column stays NULL (= no such owner).
func attributionID(v int64) *int64 {
	if v == 0 {
		return nil
	}
	return &v
}

// CallerScopeOf is the caller's organization, team and project as the plan
// pool's allocations see them: straight off the key, the project being the one
// the attribution filed the request under. A nil key gives the zero scope,
// which no allocation matches.
func CallerScopeOf(key *model.APIKey, attribution Attribution) model.CallerScope {
	if key == nil {
		return model.CallerScope{}
	}
	var scope model.CallerScope
	if key.OrgID != nil {
		scope.OrgID = *key.OrgID
	}
	if key.TeamID != nil {
		scope.TeamID = *key.TeamID
	}
	scope.ProjectID = attribution.ProjectID
	return scope
}
