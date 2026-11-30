package admin

// Audits #11 / #15: the PAT read routes took org_id straight from the
// middleware — which stamped 0 for everyone, i.e. "no filter" — so every PAT
// listed every tenant's keys and usage; only a PAT's own issuer could revoke
// it; and a demotion revoked nothing.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// --- read handlers ---

type patListSpy struct {
	listCalls      []int64 // org ids List was asked for
	listByTeamCall []int64 // team ids ListByTeam was asked for
}

func (s *patListSpy) List(_ context.Context, orgID int64) ([]model.APIKey, error) {
	s.listCalls = append(s.listCalls, orgID)
	return []model.APIKey{{ID: 1, Name: "everywhere"}}, nil
}

func (s *patListSpy) ListByTeam(_ context.Context, teamID int64) ([]model.APIKey, error) {
	s.listByTeamCall = append(s.listByTeamCall, teamID)
	return []model.APIKey{{ID: 2, Name: "team-only", TeamID: &teamID}}, nil
}

// patAggSpy records which aggregation the usage handler chose.
type patAggSpy struct {
	unscopedOrg   int64
	teamUsed      bool
	teamOrg, team int64
}

func (a *patAggSpy) DailySummary(_ context.Context, orgID int64, _ time.Time) ([]DailyAgg, error) {
	a.unscopedOrg = orgID
	return []DailyAgg{{Date: "2026-11-01", Requests: 100}}, nil
}

func (a *patAggSpy) DailySummaryForTeam(_ context.Context, orgID, teamID int64, _ time.Time) ([]DailyAgg, error) {
	a.teamUsed, a.teamOrg, a.team = true, orgID, teamID
	return []DailyAgg{{Date: "2026-11-01", Requests: 3}}, nil
}

func patScopedCall(t *testing.T, h *PATReadHandler, roleName string, orgID, teamID int64, invoke func(*PATReadHandler, *gin.Context)) *httptest.ResponseRecorder {
	t.Helper()
	c, w := newTestContext(t, http.MethodGet, "/x", nil)
	setAdminContext(c, 1, 1, roleName)
	c.Set("org_id", orgID)
	c.Set("team_id", teamID)
	invoke(h, c)
	return w
}

func TestPATRead_NonAdminIsScopedToTheirTeam(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	newKeys := func(spy *patListSpy) *PATReadHandler {
		return NewPATReadHandler(PATReadDeps{KeyLister: spy, UsageSummer: patUsageSummerFunc(func(context.Context, []int64) (map[int64]UsageAgg, error) {
			return nil, nil
		})})
	}

	t.Run("platform admin sees the whole instance", func(t *testing.T) {
		t.Parallel()
		spy := &patListSpy{}
		w := patScopedCall(t, newKeys(spy), model.RoleAdmin, 0, 0, (*PATReadHandler).Keys)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, []int64{0}, spy.listCalls, "admin lists with org 0 (unscoped)")
		assert.Empty(t, spy.listByTeamCall)
	})

	t.Run("a team member sees their team only", func(t *testing.T) {
		t.Parallel()
		spy := &patListSpy{}
		w := patScopedCall(t, newKeys(spy), model.RoleMember, 9, 7, (*PATReadHandler).Keys)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Empty(t, spy.listCalls, "the org-wide listing must not be used for a non-admin")
		assert.Equal(t, []int64{7}, spy.listByTeamCall)
		assert.Contains(t, w.Body.String(), "team-only")
		assert.NotContains(t, w.Body.String(), "everywhere")
	})

	t.Run("a non-admin without a team sees nothing", func(t *testing.T) {
		t.Parallel()
		spy := &patListSpy{}
		w := patScopedCall(t, newKeys(spy), model.RoleViewer, 9, 0, (*PATReadHandler).Keys)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Empty(t, spy.listCalls, "org_id alone must not widen the listing to the org")
		assert.Empty(t, spy.listByTeamCall)
		assert.Contains(t, w.Body.String(), `"data":[]`)
	})

	t.Run("budgets follow the same listing", func(t *testing.T) {
		t.Parallel()
		spy := &patListSpy{}
		h := NewPATReadHandler(PATReadDeps{KeyLister: spy, BudgetSpent: patBudgetSpentFunc(func(_ context.Context, _, _, _ string) float64 { return 0 })})
		w := patScopedCall(t, h, model.RoleMember, 9, 7, (*PATReadHandler).Budgets)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, []int64{7}, spy.listByTeamCall)
		assert.Empty(t, spy.listCalls)
	})
}

func TestPATRead_UsageFollowsTheTeamScope(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct {
		name  string
		role  string
		org   int64
		team  int64
		isMem bool
	}{
		{"admin", model.RoleAdmin, 0, 0, false},
		{"member", model.RoleMember, 9, 7, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			agg := &patAggSpy{}
			h := NewPATReadHandler(PATReadDeps{UsageAgg: agg})
			w := patScopedCall(t, h, tc.role, tc.org, tc.team, (*PATReadHandler).Usage)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			if tc.isMem {
				assert.True(t, agg.teamUsed, "a member must be aggregated for their team")
				assert.Equal(t, tc.org, agg.teamOrg)
				assert.Equal(t, tc.team, agg.team)
			} else {
				assert.False(t, agg.teamUsed)
				assert.Equal(t, int64(0), agg.unscopedOrg)
			}
		})
	}

	t.Run("a member without a team gets an empty summary without querying", func(t *testing.T) {
		t.Parallel()
		agg := &patAggSpy{}
		h := NewPATReadHandler(PATReadDeps{UsageAgg: agg})
		w := patScopedCall(t, h, model.RoleMember, 9, 0, (*PATReadHandler).Usage)
		require.Equal(t, http.StatusOK, w.Code)
		assert.False(t, agg.teamUsed)
		assert.Zero(t, agg.unscopedOrg)
		assert.Contains(t, w.Body.String(), `"days":[]`)
	})

	t.Run("an aggregator that cannot narrow by team is not used for a member", func(t *testing.T) {
		t.Parallel()
		used := false
		h := NewPATReadHandler(PATReadDeps{UsageAgg: patUsageAggFunc(func(context.Context, int64, time.Time) ([]DailyAgg, error) {
			used = true
			return nil, nil
		})})
		w := patScopedCall(t, h, model.RoleMember, 9, 7, (*PATReadHandler).Usage)
		assert.Equal(t, http.StatusInternalServerError, w.Code, "fail closed: never fall back to the org-wide aggregation")
		assert.False(t, used)
	})
}

// --- revocation ---

// Only the issuing user could revoke a PAT, so one left behind by a demoted
// or departed admin had nobody left able to kill it.
func TestPATAdmin_Revoke_PlatformAdminOverridesOwnership(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		role  string
		owner int64
	}{
		{model.RoleAdmin, 0},
		{model.RoleOrgAdmin, 1},
	} {
		patSvc, _ := defaultPATMocks()
		var gotOwner int64
		patSvc.revokeFn = func(_ context.Context, id, userID int64) error {
			gotOwner = userID
			return nil
		}
		h := newPATHandler(patSvc, nil)
		c, _ := newTestContext(t, http.MethodDelete, "/admin/api/pats/7", nil)
		setAdminContext(c, 1, 2, tc.role)
		setPathParams(c, gin.Params{{Key: "id", Value: "7"}})
		h.Revoke(c)
		assert.Equal(t, tc.owner, gotOwner, "role %q: the owner filter passed to the service", tc.role)
	}
}

func TestPatService_RevokeAllForUser(t *testing.T) {
	t.Parallel()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.PatToken{}))
	svc := service.NewPatService(repository.NewPatTokenRepo(db))
	ctx := context.Background()

	mk := func(user int64, name string) string {
		res, err := svc.Create(ctx, user, []string{"key:list"}, name, []string{"key:list"})
		require.NoError(t, err)
		return res.Plaintext
	}
	alice1, alice2 := mk(1, "a1"), mk(1, "a2")
	bob := mk(2, "b1")

	require.NoError(t, svc.RevokeAllForUser(ctx, 1))

	for _, plain := range []string{alice1, alice2} {
		_, err := svc.Validate(ctx, plain)
		assert.ErrorIs(t, err, service.ErrPatInactive, "every PAT of user 1 must be revoked")
	}
	_, err = svc.Validate(ctx, bob)
	assert.NoError(t, err, "another user's PAT is untouched")

	// The ownership filter: only userID 0 (the platform override) revokes a foreign PAT.
	bobTok, err := svc.Validate(ctx, bob)
	require.NoError(t, err)
	assert.ErrorIs(t, svc.Revoke(ctx, bobTok.ID, 1), service.ErrPatTokenNotFound, "another user's PAT stays foreign")
	require.NoError(t, svc.Revoke(ctx, bobTok.ID, 0), "the platform override revokes it")
	_, err = svc.Validate(ctx, bob)
	assert.ErrorIs(t, err, service.ErrPatInactive)
}

// RevokeUserCredentials is what a demotion / disablement / admin password
// reset calls: sessions (token version) and PATs end together.
func TestRevokeUserCredentials_EndsSessionsAndPATs(t *testing.T) {
	t.Parallel()
	e := newRevocationEnv(t)
	require.NoError(t, e.db.AutoMigrate(&model.PatToken{}))
	patSvc := service.NewPatService(repository.NewPatTokenRepo(e.db))
	pat, err := patSvc.Create(context.Background(), e.user.ID, []string{"key:list"}, "ci", []string{"key:list"})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, serveWith(e.router, e.session).Code)
	_, err = patSvc.Validate(context.Background(), pat.Plaintext)
	require.NoError(t, err)

	require.NoError(t, RevokeUserCredentials(context.Background(), e.db, e.user.ID))

	assert.Equal(t, http.StatusUnauthorized, serveWith(e.router, e.session).Code, "sessions are revoked")
	_, err = patSvc.Validate(context.Background(), pat.Plaintext)
	assert.ErrorIs(t, err, service.ErrPatInactive, "personal access tokens are revoked")
}
