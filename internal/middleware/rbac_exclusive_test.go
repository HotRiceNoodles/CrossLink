package middleware

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Audit #14: admin-exclusive actions were only checked when a role is
// written, so a grant made before an action became exclusive — or a
// role_permissions row inserted directly — kept working for a tenant role.
// They are now enforced on every request.
func TestRequireAction_EnforcesAdminExclusiveAtRuntime(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	assert.True(t, model.AdminExclusiveActions["debug:list"], "debug:list must be admin-exclusive")
	assert.True(t, model.AdminExclusiveActions["debug:clear"], "debug:clear must be admin-exclusive")

	cache := &PermissionCache{}
	cache.perms = map[int64]map[string]bool{
		5: {"system:view": true}, // a stale grant sitting on a non-admin role
		1: {"system:view": true}, // the platform admin role
	}
	// system:view is Community-tier, so the tier gate does not interfere.
	for _, tc := range []struct {
		roleID   int64
		roleName string
		allowed  bool
	}{
		{5, model.RoleOrgAdmin, false},
		{5, model.RoleMember, false},
		{5, "", false},
		{1, model.RoleAdmin, true},
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/admin/api/system/config", nil)
		c.Set("role_id", tc.roleID)
		c.Set("role_name", tc.roleName)
		RequireAction(cache, "system:view")(c)

		if tc.allowed {
			assert.False(t, c.IsAborted(), "role %q must keep its exclusive action", tc.roleName)
		} else {
			assert.Equal(t, http.StatusForbidden, w.Code, "role %q holds a stale exclusive grant and must be denied", tc.roleName)
		}
	}
}

// Audit #14: the replay branch skipped the key's IP binding, so an IP-bound
// key could be used — and its quota spent — through the debug surface from
// the gateway host, an address the binding never allowed.
func TestReplay_IPBoundKeyIsRefused(t *testing.T) {
	t.Parallel()
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, gdb.AutoMigrate(&model.APIKey{}, &model.APIKeyHash{}))
	cp, err := crypto.NewProvider("standard")
	require.NoError(t, err)
	keySvc := service.NewKeyService(repository.NewAPIKeyRepo(gdb), repository.NewAPIKeyHashRepo(gdb), gdb, cp, nil)
	require.NoError(t, gdb.Create(&model.APIKey{ID: 1, Name: "ip-bound", KeyHash: "hash-1", KeyPrefix: "sk-test", Status: 1}).Error)

	router := func(policy service.IPPolicy) *gin.Engine {
		r := setupRouter()
		_ = r.SetTrustedProxies(nil)
		r.Use(Auth("", keySvc, nil, policy, nil, nil))
		r.GET("/test", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
		return r
	}

	// A policy that admits no address refuses the replay origin as well.
	w := replayRequest(router(denyAllIPPolicy{}), MintReplayToken(1), "127.0.0.1:5555")
	assert.Equal(t, http.StatusForbidden, w.Code, "an IP-bound key must not be replayable from the gateway host: %s", w.Body.String())

	// Without IP binding (Community's Noop policy) replay is unaffected.
	w = replayRequest(router(service.NoopPolicy{}), MintReplayToken(1), "127.0.0.1:5555")
	assert.Equal(t, http.StatusOK, w.Code, fmt.Sprintf("unbound key: %s", w.Body.String()))
}
