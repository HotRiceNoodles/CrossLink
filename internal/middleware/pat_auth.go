package middleware

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/crosslink/internal/license"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

// PATValidator is the consumer-side interface of PatService used by PAT auth.
type PATValidator interface {
	Validate(ctx context.Context, plaintext string) (*model.PatToken, error)
	TouchLastUsed(ctx context.Context, id int64) error
}

// UserResolver is the consumer-side interface of repository.UserRepo.
type UserResolver interface {
	GetByID(ctx context.Context, id int64) (*model.User, error)
}

// PATOrgMembershipResolver is the consumer-side interface of OrgRepo for
// membership lookups.
type PATOrgMembershipResolver interface {
	GetMemberByUserID(ctx context.Context, userID int64) (*model.OrgMember, error)
}

// PATOrgStatusResolver is the consumer-side interface of OrgRepo for the
// organization row itself. A membership resolver that also provides it gets
// the tenant-stop enforcement point the JWT chain and the gateway have: a
// token whose owner belongs to a disabled organization is refused. A failed
// lookup is not a disabled organization.
type PATOrgStatusResolver interface {
	GetByID(ctx context.Context, id int64) (*model.Organization, error)
}

// PATTeamMembershipResolver is the consumer-side interface of TeamRepo for
// membership lookups.
type PATTeamMembershipResolver interface {
	ListByUserID(ctx context.Context, userID int64) ([]model.Team, error)
}

// PATAuthMiddleware authenticates requests via a Personal Access Token
// (Bearer clpat_...) and enforces the token's scopes for the given action.
//
// Unlike JWTAuthMiddleware it never reads cookies (CSRF defense): PATs are
// machine-issued secrets passed only via the Authorization header.
//
// This form resolves no tenant membership: every request is stamped org_id 0
// and team_id 0. The read handlers treat a non-admin without a team as
// having nothing to scope to, so this fails closed for them; use
// PATAuthMiddlewareScoped wherever non-admin PAT holders exist.
func PATAuthMiddleware(patSvc PATValidator, users UserResolver, action string) gin.HandlerFunc {
	return PATAuthMiddlewareScoped(patSvc, users, nil, nil, action)
}

// PATAuthMiddlewareScoped is PATAuthMiddleware with the caller's tenant
// membership resolved from the database on every request, exactly as
// JWTAuthMiddleware does: org and role from the org membership, team from the
// first team membership. An Enterprise caller that is not the platform admin
// and belongs to no org is refused (the OrgScopeGuard rule).
//
// It used to hardcode org_id = 0 for everyone — and the repository layer reads
// 0 as "no filter" — so a PAT issued while its owner was an admin kept
// returning every tenant's keys and usage after the owner was demoted
// (audit #11).
func PATAuthMiddlewareScoped(patSvc PATValidator, users UserResolver, orgs PATOrgMembershipResolver, teams PATTeamMembershipResolver, action string) gin.HandlerFunc {
	return func(c *gin.Context) {
		// 1. Authorization header only, "Bearer clpat_" prefix.
		header := c.GetHeader("Authorization")
		if !strings.HasPrefix(header, "Bearer "+service.PatTokenPrefix) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing or invalid authorization"})
			return
		}
		token := strings.TrimPrefix(header, "Bearer ")
		if len(token) <= len(service.PatTokenPrefix) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing or invalid authorization"})
			return
		}

		// 2. Validate — uniform 401, no reason leakage (anti-enumeration).
		tok, err := patSvc.Validate(c.Request.Context(), token)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
			return
		}

		// 3. Scope check — fail-closed on unparseable scopes.
		scopes, err := tok.ScopeList()
		if err != nil {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "insufficient permissions"})
			return
		}
		allowed := false
		for _, sc := range scopes {
			if sc == action {
				allowed = true
				break
			}
		}
		if !allowed {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "insufficient permissions"})
			return
		}

		// 4. Fresh user lookup — reject missing or disabled users.
		user, err := users.GetByID(c.Request.Context(), tok.UserID)
		if err != nil || user.Status == 0 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
			return
		}

		// 5. Context injection — keys must match the JWT chain exactly so
		// downstream RequireAction/handlers work unchanged.
		c.Set("user_id", user.ID)
		c.Set("username", user.Username)
		c.Set("role_id", user.RoleID)
		c.Set("role_name", user.Role.Name)

		// Tenant scope from live membership (the platform admin has none).
		// The role NAME is read from the fresh user row, so a demoted owner
		// is scoped — and authorized — as what they are now.
		orgID, orgRole, teamID := int64(0), "", int64(0)
		if user.Role.Name != model.RoleAdmin {
			if orgs != nil {
				if member, err := orgs.GetMemberByUserID(c.Request.Context(), user.ID); err == nil && member != nil {
					orgID, orgRole = member.OrgID, member.Role
				}
			}
			if teams != nil {
				if list, err := teams.ListByUserID(c.Request.Context(), user.ID); err == nil && len(list) > 0 {
					teamID = list[0].ID
				}
			}
			if orgID == 0 && license.G().CurrentTier() == license.TierEnterprise {
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
					"error":      "no organization context: switch to an organization or contact an administrator",
					"error_code": "org_scope_required",
				})
				return
			}
			if orgID != 0 {
				if statuses, ok := orgs.(PATOrgStatusResolver); ok {
					if org, err := statuses.GetByID(c.Request.Context(), orgID); err == nil && org != nil && org.Status != 1 {
						c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "organization disabled", "error_code": "org_disabled"})
						return
					}
				}
			}
		}
		c.Set("org_id", orgID)
		c.Set("org_role", orgRole)
		c.Set("team_id", teamID)
		c.Set("pat_id", tok.ID)
		c.Set("pat_scopes", scopes)

		// Async last-used touch — never block the request path, but bound it:
		// un-timed Background goroutines pile up when the DB hangs.
		patID := tok.ID
		go func() {
			tctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = patSvc.TouchLastUsed(tctx, patID)
		}()

		c.Next()
	}
}
