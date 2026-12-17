package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type attributionTeamRepo struct {
	team *model.Team
	err  error
}

func (r attributionTeamRepo) GetByID(context.Context, int64) (*model.Team, error) {
	return r.team, r.err
}

func attributionContext(t *testing.T, key *model.APIKey, signedIn int64) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	if key != nil {
		c.Set("api_key", key)
	}
	if signedIn != 0 {
		c.Set("user_id", signedIn)
	}
	return c, rec
}

func TestAttributionResolve(t *testing.T) {
	t.Parallel()

	holder, project, teamID, costCenter := int64(7), int64(3), int64(5), int64(9)
	key := &model.APIKey{ID: 11, CreatedByID: &holder, ProjectID: &project, TeamID: &teamID}

	t.Run("stamps the key holder, its project and the team cost center", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cache := NewTeamCache(attributionTeamRepo{team: &model.Team{CostCenterID: &costCenter}}, ctx)
		c, _ := attributionContext(t, key, 0)
		AttributionResolve(cache)(c)

		require.Equal(t, service.Attribution{UserID: 7, ProjectID: 3, CostCenterID: 9}, UsageAttribution(c))
	})

	t.Run("a failing team lookup leaves the cost center out and lets the request through", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cache := NewTeamCache(attributionTeamRepo{err: errors.New("db down")}, ctx)
		c, rec := attributionContext(t, key, 0)

		AttributionResolve(cache)(c)

		require.Equal(t, service.Attribution{UserID: 7, ProjectID: 3}, UsageAttribution(c))
		require.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("hands the caller's scope to the resolver on the request context", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		orgID := int64(21)
		scopedKey := &model.APIKey{ID: 12, CreatedByID: &holder, ProjectID: &project, TeamID: &teamID, OrgID: &orgID}
		cache := NewTeamCache(attributionTeamRepo{team: &model.Team{CostCenterID: &costCenter}}, ctx)

		c, _ := attributionContext(t, scopedKey, 0)
		AttributionResolve(cache)(c)
		require.Equal(t, model.CallerScope{OrgID: 21, TeamID: 5, ProjectID: 3}, router.CallerScopeFrom(c.Request.Context()),
			"the plan pool's allocations read who is asking off the request context")

		// A playground call carries no key, so no allocation covers it.
		c, _ = attributionContext(t, nil, 42)
		AttributionResolve(cache)(c)
		require.Equal(t, model.CallerScope{}, router.CallerScopeFrom(c.Request.Context()))
	})

	t.Run("AttributeUsage copies the stamp onto the entry", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cache := NewTeamCache(attributionTeamRepo{team: &model.Team{CostCenterID: &costCenter}}, ctx)
		c, _ := attributionContext(t, key, 0)
		AttributionResolve(cache)(c)

		entry := &service.UsageEntry{APIKeyID: key.ID}
		require.Same(t, entry, AttributeUsage(c, entry))
		require.Equal(t, service.UsageEntry{APIKeyID: 11, UserID: 7, ProjectID: 3, CostCenterID: 9}, *entry)
	})
}

// Admin routes never mount AttributionResolve; the playground and the provider
// test still attribute the signed-in caller.
func TestUsageAttribution_WithoutTheResolveMiddleware(t *testing.T) {
	t.Parallel()

	c, _ := attributionContext(t, nil, 42)
	require.Equal(t, service.Attribution{UserID: 42}, UsageAttribution(c))

	none, _ := attributionContext(t, nil, 0)
	require.Equal(t, service.Attribution{}, UsageAttribution(none))
}
