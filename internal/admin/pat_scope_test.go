package admin

// Audits #11 / #15: the PAT read routes took org_id straight from the
// middleware — which stamped 0 for everyone, i.e. "no filter" — so every PAT
// listed every tenant's keys and usage; only a PAT's own issuer could revoke
// it; and a demotion revoked nothing.

import (
	"context"
	"encoding/json"
	"fmt"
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

// patAggSpy records which aggregation the usage handler chose, and the cost it
// asked to sum.
type patAggSpy struct {
	unscopedOrg   int64
	costSQL       string
	teamUsed      bool
	teamOrg, team int64
}

func (a *patAggSpy) DailySummary(_ context.Context, orgID int64, costSQL string, _ time.Time) ([]DailyAgg, error) {
	a.unscopedOrg, a.costSQL = orgID, costSQL
	return []DailyAgg{{Date: "2026-11-01", Requests: 100}}, nil
}

func (a *patAggSpy) DailySummaryForTeam(_ context.Context, orgID, teamID int64, costSQL string, _ time.Time) ([]DailyAgg, error) {
	a.teamUsed, a.teamOrg, a.team, a.costSQL = true, orgID, teamID, costSQL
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

	t.Run("an org admin inside their organization lists it", func(t *testing.T) {
		t.Parallel()
		spy := &patListSpy{}
		w := patScopedCall(t, newKeys(spy), model.RoleOrgAdmin, 9, 0, (*PATReadHandler).Keys)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, []int64{9}, spy.listCalls, "listed by their organization")
		assert.Empty(t, spy.listByTeamCall)
		assert.Contains(t, w.Body.String(), "everywhere")
	})

	t.Run("an org admin who is in a team too still lists the organization", func(t *testing.T) {
		t.Parallel()
		spy := &patListSpy{}
		patScopedCall(t, newKeys(spy), model.RoleOrgAdmin, 9, 7, (*PATReadHandler).Keys)
		assert.Equal(t, []int64{9}, spy.listCalls)
		assert.Empty(t, spy.listByTeamCall)
	})

	t.Run("an org admin with no organization sees nothing", func(t *testing.T) {
		t.Parallel()
		spy := &patListSpy{}
		w := patScopedCall(t, newKeys(spy), model.RoleOrgAdmin, 0, 0, (*PATReadHandler).Keys)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Empty(t, spy.listCalls, "org 0 would list every organization: the whole-org listing must not be used")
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
		name    string
		role    string
		org     int64
		team    int64
		isMem   bool
		costSQL string
	}{
		{"admin", model.RoleAdmin, 0, 0, false, "cost"},
		{"member", model.RoleMember, 9, 7, true, usageBillableSQL},
		{"org admin inside their organization", model.RoleOrgAdmin, 9, 0, false, usageBillableSQL},
		{"org admin who is in a team too", model.RoleOrgAdmin, 9, 7, false, usageBillableSQL},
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
				assert.Equal(t, tc.org, agg.unscopedOrg, "aggregated for the organization; 0 = unscoped")
			}
			assert.Equal(t, tc.costSQL, agg.costSQL, "only the platform admin reads the upstream cost")
		})
	}

	t.Run("an org admin with no organization gets an empty summary without querying", func(t *testing.T) {
		t.Parallel()
		agg := &patAggSpy{}
		h := NewPATReadHandler(PATReadDeps{UsageAgg: agg})
		w := patScopedCall(t, h, model.RoleOrgAdmin, 0, 0, (*PATReadHandler).Usage)
		require.Equal(t, http.StatusOK, w.Code)
		assert.False(t, agg.teamUsed)
		assert.Zero(t, agg.unscopedOrg)
		assert.Empty(t, agg.costSQL)
		assert.Contains(t, w.Body.String(), `"days":[]`)
	})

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

// The cost a PAT reads is the customer-billable one for everyone but the
// platform admin, who reads the upstream one — the rule of /usage and of
// DataLens (ux-governance-plan §18). The read routes used to sum the upstream
// cost for every caller.
func TestPATRead_UsageSumsTheCostBasisOfTheRole(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))
	org, team := int64(9), int64(7)
	for i := 0; i < 2; i++ {
		// Billed at twice the upstream cost, as a key with a multiplier of 2 is.
		require.NoError(t, db.Create(&model.UsageLog{
			RequestID: fmt.Sprintf("pat-basis-%d", i), OrgID: &org, TeamID: &team,
			Cost: 3, BillableCost: 6, Currency: "CNY", RouteType: "openai", StatusCode: 200,
			CreatedAt: time.Now().UTC().Add(-time.Minute),
		}).Error)
	}

	for _, tc := range []struct {
		name string
		role string
		org  int64
		team int64
		want float64
	}{
		{"platform admin reads the upstream cost", model.RoleAdmin, 0, 0, 6},
		{"org admin reads the billable cost", model.RoleOrgAdmin, 9, 0, 12},
		{"team member reads the billable cost", model.RoleMember, 9, 7, 12},
	} {
		// Sequential: the subtests share one in-memory SQLite database.
		t.Run(tc.name, func(t *testing.T) {
			h := NewPATReadHandler(PATReadDeps{UsageAgg: &GormUsageAggregator{DB: db}})
			w := patScopedCall(t, h, tc.role, tc.org, tc.team, (*PATReadHandler).Usage)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var resp struct {
				Data struct {
					Total patUsageTotalDTO `json:"total"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.InDelta(t, 2, resp.Data.Total.Requests, 0)
			assert.InDelta(t, tc.want, resp.Data.Total.Cost, 0.0001)
		})
	}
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
