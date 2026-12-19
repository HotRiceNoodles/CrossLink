package middleware

import (
	"net/http"

	"github.com/crosslink/internal/license"
	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
)

// Auth-permission degradation flag (audit item 2): set by the JWT middleware
// when the caller's role/status could not be resolved from the DB (lookup
// error other than not-found). Action-gated routes fail CLOSED in that state —
// high-risk operations must not proceed on unverified permission data — while
// endpoints without RequireAction keep serving with the token's bounded
// staleness. Defined here (not in admin) because admin imports this package.
const ctxAuthPermDegraded = "auth_perm_degraded"

// MarkAuthPermDegraded flags the request as having unresolved permission data.
func MarkAuthPermDegraded(c *gin.Context) { c.Set(ctxAuthPermDegraded, true) }

// AuthPermDegraded reports whether permission data was unavailable for this
// request (set by MarkAuthPermDegraded upstream in the middleware chain).
func AuthPermDegraded(c *gin.Context) bool {
	v, ok := c.Get(ctxAuthPermDegraded)
	b, _ := v.(bool)
	return ok && b
}

// ctxAggregateReader marks a request that passed the gate of an aggregate
// route for a caller who reads aggregates and no rows (NoteAggregateRoute).
const ctxAggregateReader = "aggregate_reader"

// NoteAggregateRoute is called by the action gates once a request is through,
// with the action its route reads through and a way to ask about the caller's
// other actions. A caller who reads aggregates and no rows
// (model.ReadsAggregatesOnly) — the custom role holding usage:stats without
// usage:list, as the built-in summary viewer does — reads the whole
// organization on that route instead of one team's share. A route that reads
// rows never marks the request, so the row scope (keys, usage rows, budgets)
// is unchanged for that caller. The scope predicates act on the mark only for
// a caller with an organization; a single-tenant instance has none.
func NoteAggregateRoute(c *gin.Context, action string, has func(string) bool) {
	if model.AggregateActions[action] && model.ReadsAggregatesOnly(has) {
		c.Set(ctxAggregateReader, true)
	}
}

// AggregateReader reports whether NoteAggregateRoute marked this request.
func AggregateReader(c *gin.Context) bool { return c.GetBool(ctxAggregateReader) }

func getRoleID(c *gin.Context) int64 {
	id, _ := c.Get("role_id")
	if v, ok := id.(int64); ok {
		return v
	}
	return 0
}

// Deprecated: Only used by RequireRole, which is itself deprecated.
func getRoleName(c *gin.Context) string {
	name, _ := c.Get("role_name")
	if v, ok := name.(string); ok {
		return v
	}
	return ""
}

// RequireRole is a coarse-grained role-name check middleware.
// Deprecated: Prefer RequireAction for fine-grained permission control.
// This function is retained for potential future use but no routes currently use it.
func RequireRole(roles ...string) gin.HandlerFunc {
	allowed := make(map[string]bool, len(roles))
	for _, r := range roles {
		allowed[r] = true
	}
	return func(c *gin.Context) {
		if !allowed[getRoleName(c)] {
			c.JSON(http.StatusForbidden, gin.H{"error": "insufficient permissions"})
			c.Abort()
			return
		}
		c.Next()
	}
}

// RequireAction checks if the caller's role has the specified action permission.
func RequireAction(cache *PermissionCache, action string) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Audit item 2: when the JWT middleware could not resolve the caller's
		// role/status from the DB, action-gated (high-risk) operations fail
		// closed instead of trusting unverified permission data.
		if AuthPermDegraded(c) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "permission data unavailable, retry shortly", "error_code": "auth_degraded"})
			c.Abort()
			return
		}
		roleID := getRoleID(c)
		if !cache.HasPermission(roleID, action) {
			c.JSON(http.StatusForbidden, gin.H{"error": "insufficient permissions"})
			c.Abort()
			return
		}
		// Admin-exclusive actions are enforced per request, not only when a
		// role is written: the grant-time check (RoleRepo.SetPermissions /
		// CreateWithPermissions) stops new grants, so a row granted before an
		// action became exclusive — or inserted directly — kept working
		// (audit #14, debug:*).
		if model.AdminExclusiveActions[action] && getRoleName(c) != model.RoleAdmin {
			c.JSON(http.StatusForbidden, gin.H{"error": "insufficient permissions"})
			c.Abort()
			return
		}
		if !license.TierAllowsAction(action) {
			c.JSON(http.StatusForbidden, gin.H{
				"error":       "feature not available in current edition",
				"code":        "TIER_REQUIRED",
				"tier_needed": tierNeededFor(action),
			})
			c.Abort()
			return
		}
		NoteAggregateRoute(c, action, func(a string) bool { return cache.HasPermission(roleID, a) })
		c.Next()
	}
}

func tierNeededFor(action string) string {
	if _, ok := license.TierActionSet[license.TierCommunity][action]; ok {
		return license.TierCommunity
	}
	if _, ok := license.TierActionSet[license.TierPro][action]; ok {
		return license.TierPro
	}
	return license.TierEnterprise
}

// RequireAnyAction passes a caller whose role holds any one of the actions. It
// is for a route that serves two kinds of reader — the trend charts belong to
// whoever reads the rows and to whoever reads only the aggregates. Each action
// is checked the way RequireAction checks it (degraded fail-closed, admin
// exclusive, edition); a caller held back only by the edition is told so.
func RequireAnyAction(cache *PermissionCache, actions ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if AuthPermDegraded(c) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "permission data unavailable, retry shortly", "error_code": "auth_degraded"})
			c.Abort()
			return
		}
		roleID := getRoleID(c)
		unlicensed := ""
		for _, action := range actions {
			if !cache.HasPermission(roleID, action) {
				continue
			}
			if model.AdminExclusiveActions[action] && getRoleName(c) != model.RoleAdmin {
				continue
			}
			if !license.TierAllowsAction(action) {
				if unlicensed == "" {
					unlicensed = action
				}
				continue
			}
			NoteAggregateRoute(c, action, func(a string) bool { return cache.HasPermission(roleID, a) })
			c.Next()
			return
		}
		if unlicensed != "" {
			c.JSON(http.StatusForbidden, gin.H{
				"error":       "feature not available in current edition",
				"code":        "TIER_REQUIRED",
				"tier_needed": tierNeededFor(unlicensed),
			})
			c.Abort()
			return
		}
		c.JSON(http.StatusForbidden, gin.H{"error": "insufficient permissions"})
		c.Abort()
	}
}
