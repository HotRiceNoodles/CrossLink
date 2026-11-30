package admin

import (
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// scopeOrg restricts a query to the caller's organization.
//
// The repository layer treats org_id = 0 as "no filter", so a handler that
// fetches a row by bare id — or lists without a scope — hands every tenant's
// rows to any caller. The usage endpoints already follow this rule
// (applyOrgScope / applyTeamScope); the behavior ledger did not (audits
// #26 / #30), and neither did the MCP permission and provider-model write
// paths in their own way (#6 / #25).
//
// The platform admin is unrestricted. Anyone else must carry an org: without
// one the query matches nothing rather than everything.
func scopeOrg(query *gorm.DB, c *gin.Context) *gorm.DB {
	if IsAdmin(c) {
		return query
	}
	orgID := GetOrgID(c)
	if orgID <= 0 {
		return query.Where("1 = 0")
	}
	return query.Where("org_id = ?", orgID)
}
