package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type attributionTeamStub struct{ team *model.Team }

func (s attributionTeamStub) GetByID(context.Context, int64) (*model.Team, error) { return s.team, nil }

// A usage row built on a request carries the request's attribution end to
// end: the stamp AttributionResolve leaves on the context reaches the four
// usage_logs columns through the WAL-backed submit path.
func TestUsageRows_CarryTheRequestAttribution(t *testing.T) {
	t.Parallel()
	db := newUsageDB(t)

	cacheCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	costCenter := int64(9)
	cache := middleware.NewTeamCache(attributionTeamStub{team: &model.Team{CostCenterID: &costCenter}}, cacheCtx)
	holder, project, application := int64(7), int64(3), int64(4)
	key := &model.APIKey{ID: 990655, TeamID: ptrTeam(990654), CreatedByID: &holder, ProjectID: &project, ApplicationID: &application}

	stamped := func(i int) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Set("request_id", fmt.Sprintf("00000000-0000-0000-0000-%012d", i))
		c.Set("api_key", key)
		c.Set("org_id", int64(990653))
		middleware.AttributionResolve(cache)(c)
		return c
	}

	// Cache HIT path.
	c := stamped(1)
	c.Set("cache_hit_latency_ms", int64(2))
	NewCacheHitBiller(db.svc)(c, &service.CacheEntry{Model: "m", InputTokens: 12, OutputTokens: 6}, service.CacheCost{Cost: 0.01})

	// Request-stage rejection (parse / modality / resolve).
	logRequestStageError(db.svc, stamped(2), "openai", "m", http.StatusBadRequest, "bad_request", "admission", "rejected")

	// The submit path is asynchronous without an armed pool; poll with a deadline.
	deadline := time.Now().Add(5 * time.Second)
	for {
		rows, _ := db.count(t)
		if rows == 2 {
			break
		}
		require.True(t, time.Now().Before(deadline), "usage rows = %d, want 2", rows)
		time.Sleep(20 * time.Millisecond)
	}

	type row struct {
		RouteType                        string
		UserID, ProjectID, ApplicationID *int64
		CostCenterID                     *int64
	}
	var rows []row
	require.NoError(t, db.gorm.Raw("SELECT route_type, user_id, project_id, application_id, cost_center_id FROM usage_logs ORDER BY request_id").Scan(&rows).Error)
	require.Len(t, rows, 2)
	require.Equal(t, "openai", rows[1].RouteType, "the stage-error row")
	for i, r := range rows {
		require.NotNil(t, r.UserID, "row %d", i)
		require.Equal(t, int64(7), *r.UserID, "row %d: the key holder", i)
		require.Equal(t, int64(3), *r.ProjectID, "row %d", i)
		require.Equal(t, int64(4), *r.ApplicationID, "row %d", i)
		require.Equal(t, int64(9), *r.CostCenterID, "row %d: the key's team's cost center", i)
	}
}
