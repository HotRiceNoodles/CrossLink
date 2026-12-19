package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// A role that reads aggregates and no rows is marked on the routes an
// aggregate action gates (model.ReadsAggregatesOnly) — the scope predicates
// then read the whole organization for it. A route that reads rows never
// marks the request: keys, usage rows and budgets keep the team scope for the
// same caller, whether or not it holds an aggregate action beside them.
func TestGatesMarkTheAggregateReader(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cache := &PermissionCache{}
	cache.perms = map[int64]map[string]bool{
		1: {"usage:stats": true},                     // aggregates only
		2: {"usage:stats": true, "usage:list": true}, // rows too
		3: {"usage:list": true},                      // rows only
		4: {"routing:stats": true},                   // another aggregate action
		5: {"usage:stats": true, "key:list": true},   // an aggregate reader that also holds a row action
	}
	run := func(roleID int64, gate gin.HandlerFunc) (int, bool) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/admin/api/x", nil)
		c.Set("role_id", roleID)
		c.Set("role_name", "reporter")
		gate(c)
		return w.Code, AggregateReader(c)
	}
	stats := RequireAction(cache, "usage:stats")
	trend := RequireAnyAction(cache, "usage:stats", "usage:list")

	code, marked := run(1, stats)
	require.Equal(t, http.StatusOK, code)
	require.True(t, marked, "aggregates only, on the route usage:stats gates")

	code, marked = run(1, trend)
	require.Equal(t, http.StatusOK, code)
	require.True(t, marked, "the trend route lets the aggregate reader in, and marks it")

	code, marked = run(4, RequireAction(cache, "routing:stats"))
	require.Equal(t, http.StatusOK, code)
	require.True(t, marked, "routing statistics is an aggregate action too")

	for _, tc := range []struct {
		name   string
		roleID int64
		gate   gin.HandlerFunc
		code   int
	}{
		{"reads rows too: the stats route", 2, stats, http.StatusOK},
		{"reads rows too: the trend route", 2, trend, http.StatusOK},
		{"rows only: the list route", 3, RequireAction(cache, "usage:list"), http.StatusOK},
		{"an aggregate reader on a row route it also holds: keys", 5, RequireAction(cache, "key:list"), http.StatusOK},
		{"rows only, kept out of the stats route", 3, stats, http.StatusForbidden},
	} {
		code, marked := run(tc.roleID, tc.gate)
		require.Equal(t, tc.code, code, tc.name)
		require.False(t, marked, tc.name)
	}
}
