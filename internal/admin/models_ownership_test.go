package admin

// Audit #25: the provider-model write paths shared the read scope's
// "providers.org_id = ? OR providers.org_id IS NULL", so every tenant could
// update or delete the model mappings of platform-global providers — weight,
// price, status — that all tenants route through, and add mappings to them.
// Update did not look at the caller's org at all (bare Save).

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
)

// newModelOwnershipEnv seeds one platform-global provider (org_id NULL) and
// one provider owned by org 7, each with a single mapping.
func newModelOwnershipEnv(t *testing.T) (*ModelHandler, *repository.ProviderModelCRUDRepo, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Provider{}, &model.ProviderModel{}))

	org := int64(7)
	for _, s := range []struct {
		name string
		org  *int64
	}{{"global", nil}, {"own", &org}} {
		p := &model.Provider{Name: s.name, DisplayName: s.name, AdapterType: "openai_compatible", BaseURL: "https://api.openai.com/v1", APIKey: "k", Status: 1, OrgID: s.org}
		require.NoError(t, db.Create(p).Error)
		m := &model.ProviderModel{ProviderID: p.ID, ModelName: "model-" + s.name, ProviderModel: "up-" + s.name, Weight: 1, Priority: 1, Status: 1, RoutingStrategy: "weighted_random"}
		require.NoError(t, db.Create(m).Error)
	}

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	repo := repository.NewProviderModelCRUDRepo(db)
	return NewModelHandler(repo, &noopCacheInvalidator{}, service.NewCacheService(rdb, db, config.CacheConfig{}), nil), repo, db
}

func mappingByName(t *testing.T, db *gorm.DB, name string) model.ProviderModel {
	t.Helper()
	var m model.ProviderModel
	require.NoError(t, db.Where("model_name = ?", name).First(&m).Error)
	return m
}

// org7Call runs a model handler as a non-platform caller of org 7.
func org7Call(t *testing.T, h gin.HandlerFunc, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	c, w := newTestContext(t, method, path, body)
	setAdminContext(c, 1, 1, model.RoleOrgAdmin)
	c.Set("org_id", int64(7))
	if id := path[strings.LastIndex(path, "/")+1:]; id != "models" {
		c.Params = gin.Params{{Key: "id", Value: id}}
	}
	h(c)
	return w
}

func TestModelWrites_TenantCannotTouchGlobalMappings(t *testing.T) {
	t.Parallel()
	h, repo, db := newModelOwnershipEnv(t)
	global := mappingByName(t, db, "model-global")
	id := strconv.FormatInt(global.ID, 10)

	// The catalog stays shared: the global mapping is still readable.
	_, err := repo.GetByID(t.Context(), global.ID, 7)
	require.NoError(t, err)

	w := org7Call(t, h.Update, http.MethodPut, "/admin/api/models/"+id, map[string]any{"weight": 99})
	assert.Equal(t, http.StatusNotFound, w.Code, "a tenant must not update a platform-global mapping: %s", w.Body.String())
	w = org7Call(t, h.Delete, http.MethodDelete, "/admin/api/models/"+id, nil)
	assert.Equal(t, http.StatusNotFound, w.Code, "a tenant must not delete a platform-global mapping: %s", w.Body.String())
	w = org7Call(t, h.Create, http.MethodPost, "/admin/api/models", map[string]any{
		"provider_id": global.ProviderID, "model_name": "model-added", "provider_model": "up-added",
	})
	assert.Equal(t, http.StatusNotFound, w.Code, "a tenant must not add mappings to a platform-global provider: %s", w.Body.String())

	assert.Equal(t, 1, mappingByName(t, db, "model-global").Weight, "the refused update must not change the row")
	var added int64
	require.NoError(t, db.Model(&model.ProviderModel{}).Where("model_name = ?", "model-added").Count(&added).Error)
	assert.Zero(t, added)
}

func TestModelWrites_TenantWritesOwnAndPlatformWritesGlobal(t *testing.T) {
	t.Parallel()
	h, _, db := newModelOwnershipEnv(t)

	own := mappingByName(t, db, "model-own")
	w := org7Call(t, h.Update, http.MethodPut, "/admin/api/models/"+strconv.FormatInt(own.ID, 10), map[string]any{"weight": 5})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, 5, mappingByName(t, db, "model-own").Weight)

	global := mappingByName(t, db, "model-global")
	c, w := newTestContext(t, http.MethodPut, "/admin/api/models/"+strconv.FormatInt(global.ID, 10), map[string]any{"weight": 7})
	setAdminContext(c, 1, 1, model.RoleAdmin)
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(global.ID, 10)}}
	h.Update(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, 7, mappingByName(t, db, "model-global").Weight, "the platform admin keeps full control of global mappings")
}
