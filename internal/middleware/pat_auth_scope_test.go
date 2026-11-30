package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/license"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"
)

// Audits #11 / #15: the PAT middleware stamped org_id = 0 on every request —
// and the repository layer reads 0 as "no filter" — so a PAT issued while its
// owner was an admin kept returning every tenant's rows after the demotion.

type fakeOrgMembership struct {
	member *model.OrgMember
}

func (f fakeOrgMembership) GetMemberByUserID(context.Context, int64) (*model.OrgMember, error) {
	return f.member, nil
}

type fakeTeamMembership struct {
	teams []model.Team
}

func (f fakeTeamMembership) ListByUserID(context.Context, int64) ([]model.Team, error) {
	return f.teams, nil
}

// patScopeProbe runs the middleware and reports the identity it stamped.
func patScopeProbe(t *testing.T, user *model.User, orgs PATOrgMembershipResolver, teams PATTeamMembershipResolver) (status int, orgID, teamID, roleID int64, roleName string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	pat := &fakePAT{validate: func(context.Context, string) (*model.PatToken, error) {
		return validPat(datatypes.JSON(`["key:list"]`)), nil
	}}
	var reached bool
	w, c := doReq(t, PATAuthMiddlewareScoped(pat, &fakeUsers{user: user}, orgs, teams, "key:list"), patRequest())
	if v, ok := c.Get("org_id"); ok {
		orgID, _ = v.(int64)
	}
	if v, ok := c.Get("team_id"); ok {
		teamID, _ = v.(int64)
	}
	_ = reached
	// The next handler runs only on success; detect it through IsAborted.
	if c.IsAborted() {
		return w.Code, orgID, teamID, 0, ""
	}
	roleID = getRoleID(c)
	roleName = getRoleName(c)
	return w.Code, orgID, teamID, roleID, roleName
}

func TestPATAuthScoped_DemotedOwnerIsScopedToTheirMembership(t *testing.T) {
	t.Parallel()
	demoted := &model.User{ID: 7, Username: "ex-admin", RoleID: 5, Status: 1, Role: model.Role{ID: 5, Name: model.RoleMember}}

	status, orgID, teamID, roleID, roleName := patScopeProbe(t, demoted,
		fakeOrgMembership{member: &model.OrgMember{OrgID: 9, Role: "member"}},
		fakeTeamMembership{teams: []model.Team{{ID: 3}, {ID: 4}}})

	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if orgID != 9 || teamID != 3 {
		t.Errorf("stamped org=%d team=%d, want the owner's live membership org=9 team=3 (first team)", orgID, teamID)
	}
	if roleID != 5 || roleName != model.RoleMember {
		t.Errorf("authorized as role %d/%q, want the owner's CURRENT role 5/member — never a stale admin", roleID, roleName)
	}
}

func TestPATAuthScoped_PlatformAdminStaysUnscoped(t *testing.T) {
	t.Parallel()
	// An admin who happens to sit in an org/team is still the platform scope.
	status, orgID, teamID, _, roleName := patScopeProbe(t, adminUser(),
		fakeOrgMembership{member: &model.OrgMember{OrgID: 9, Role: "member"}},
		fakeTeamMembership{teams: []model.Team{{ID: 3}}})
	if status != http.StatusOK || orgID != 0 || teamID != 0 || roleName != model.RoleAdmin {
		t.Errorf("admin: status=%d org=%d team=%d role=%q, want 200/0/0/admin", status, orgID, teamID, roleName)
	}
}

// Without membership resolvers (the plain constructor) a non-admin carries
// no tenant scope; on Enterprise that is the orgless state the admin surface
// refuses too.
func TestPATAuthScoped_EnterpriseOrglessNonAdminRefused(t *testing.T) {
	prev := license.G()
	license.SetGlobalForTest(license.NewGate(&license.VerifiedToken{Tier: license.TierEnterprise}))
	t.Cleanup(func() { license.SetGlobalForTest(prev) })

	member := &model.User{ID: 7, Username: "bob", RoleID: 5, Status: 1, Role: model.Role{ID: 5, Name: model.RoleMember}}
	w, _ := doReq(t, PATAuthMiddleware(&fakePAT{validate: func(context.Context, string) (*model.PatToken, error) {
		return validPat(datatypes.JSON(`["key:list"]`)), nil
	}}, &fakeUsers{user: member}, "key:list"), patRequest())
	if w.Code != http.StatusForbidden {
		t.Fatalf("orgless non-admin on Enterprise: status = %d, want 403 (got body %s)", w.Code, w.Body.String())
	}
}

type fakeOrgWithStatus struct {
	fakeOrgMembership
	org *model.Organization
}

func (f fakeOrgWithStatus) GetByID(context.Context, int64) (*model.Organization, error) {
	return f.org, nil
}

// The JWT chain and the gateway refuse a member of a disabled organization;
// a PAT of the same member kept working, because this chain only resolved
// the membership and never looked at the organization itself.
func TestPATAuthScoped_DisabledOrganizationRefused(t *testing.T) {
	t.Parallel()
	member := &model.User{ID: 7, Username: "bob", RoleID: 5, Status: 1, Role: model.Role{ID: 5, Name: model.RoleMember}}
	membership := fakeOrgMembership{member: &model.OrgMember{OrgID: 9, Role: "member"}}
	pat := &fakePAT{validate: func(context.Context, string) (*model.PatToken, error) {
		return validPat(datatypes.JSON(`["key:list"]`)), nil
	}}
	probe := func(org *model.Organization) *httptest.ResponseRecorder {
		w, _ := doReq(t, PATAuthMiddlewareScoped(pat, &fakeUsers{user: member}, fakeOrgWithStatus{membership, org}, nil, "key:list"), patRequest())
		return w
	}

	if w := probe(&model.Organization{ID: 9, Status: 1}); w.Code != http.StatusOK {
		t.Fatalf("active organization: status = %d, want 200 (got body %s)", w.Code, w.Body.String())
	}
	w := probe(&model.Organization{ID: 9, Status: 0})
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "org_disabled") {
		t.Fatalf("disabled organization: status = %d body %s, want 403 org_disabled", w.Code, w.Body.String())
	}
	if w := probe(nil); w.Code != http.StatusOK {
		t.Fatalf("organization lookup returned nothing: status = %d, want 200 (a failed lookup is not a disabled organization)", w.Code)
	}
}

func patRequest() *http.Request {
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer "+service.PatTokenPrefix+"token")
	return req
}
