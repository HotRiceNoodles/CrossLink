package middleware

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Audit #13: AdminBudgetCheck only checked — it never published the limited
// scopes as "budget_scopes" (BudgetCheck does), so a handler whose cost is
// only known at completion (Playground video) had nothing to settle against
// and the spend never reached the team budget.

type scopeBudgetStub struct {
	service.BudgetServiceInterface // unused here
}

func (scopeBudgetStub) CheckBudget(_ context.Context, _, _, _ string, limit float64) (float64, float64, bool) {
	return 0, limit, false
}

func adminBudgetChain(budget service.BudgetServiceInterface, tc *TeamCache, oc *OrgCache, teamID, orgID int64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("team_id", teamID)
		c.Set("org_id", orgID)
		c.Next()
	})
	r.Use(AdminBudgetCheck(budget, tc, oc))
	r.POST("/x", func(c *gin.Context) {
		v, ok := c.Get("budget_scopes")
		if !ok {
			c.String(http.StatusOK, "none")
			return
		}
		c.String(http.StatusOK, fmt.Sprint(v.([]service.BudgetScope)))
	})
	return r
}

func TestAdminBudgetCheck_PublishesBudgetScopes(t *testing.T) {
	t.Parallel()
	tc, oc, _ := newFailSafeCaches(t) // team 701: limit 100; org 701: limit 200
	budget := scopeBudgetStub{}

	w := httptest.NewRecorder()
	adminBudgetChain(budget, tc, oc, 701, 701).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/x", nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "[{team 701 monthly 100} {org 701 monthly 200}]", w.Body.String(),
		"the handler must receive the team and org scopes exactly as BudgetCheck publishes them")

	// A teamless caller in an unbudgeted org gets an empty (not absent) list.
	w = httptest.NewRecorder()
	adminBudgetChain(budget, tc, oc, 0, 0).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/x", nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "[]", w.Body.String())
}
