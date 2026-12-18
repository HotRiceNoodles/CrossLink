package middleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosslink/internal/license"
	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// The trend and distribution charts serve two kinds of reader — whoever reads
// the rows and whoever reads only the aggregates — so their routes take either
// action. Each action is checked the way a single-action route checks it.
func TestRequireAnyAction(t *testing.T) {
	gin.SetMode(gin.TestMode)
	require.False(t, license.TierAllowsAction("datalens:view"), "precondition: no license is loaded, datalens:view is Pro")

	cache := &PermissionCache{}
	cache.perms = map[int64]map[string]bool{
		1: {"usage:stats": true, "usage:list": true, "system:view": true},
		2: {"usage:stats": true},
		3: {"usage:list": true},
		4: {"system:view": true},
		5: {"datalens:view": true},
	}
	run := func(roleID int64, roleName string, degraded bool, actions ...string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/admin/api/usage/daily", nil)
		c.Set("role_id", roleID)
		c.Set("role_name", roleName)
		if degraded {
			MarkAuthPermDegraded(c)
		}
		RequireAnyAction(cache, actions...)(c)
		if !c.IsAborted() {
			c.Status(http.StatusOK)
		}
		return w
	}

	for _, tc := range []struct {
		name     string
		roleID   int64
		roleName string
		want     int
	}{
		{"both actions", 1, model.RoleOrgAdmin, http.StatusOK},
		{"aggregates only: the summary viewer", 2, model.RoleSummaryViewer, http.StatusOK},
		{"rows only", 3, model.RoleMember, http.StatusOK},
		{"neither", 4, model.RoleMember, http.StatusForbidden},
	} {
		w := run(tc.roleID, tc.roleName, false, "usage:stats", "usage:list")
		require.Equal(t, tc.want, w.Code, "%s: %s", tc.name, w.Body.String())
	}

	// Permission data that could not be resolved fails closed, as on a single-action route.
	require.Equal(t, http.StatusServiceUnavailable, run(1, model.RoleOrgAdmin, true, "usage:stats", "usage:list").Code)

	// An admin-exclusive action is skipped on another role, not taken because it is held.
	require.Equal(t, http.StatusForbidden, run(4, model.RoleOrgAdmin, false, "system:view", "usage:list").Code)
	require.Equal(t, http.StatusOK, run(4, model.RoleAdmin, false, "system:view", "usage:list").Code)

	// Held, but the edition does not carry it: the caller is told which edition would.
	w := run(5, model.RoleMember, false, "datalens:view", "usage:list")
	require.Equal(t, http.StatusForbidden, w.Code)
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Equal(t, "TIER_REQUIRED", body["code"])
	require.Equal(t, license.TierPro, body["tier_needed"])
}
