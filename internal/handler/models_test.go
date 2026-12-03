package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/crosslink/internal/model"
)

// Audit #16: /v1/models was never part of the allowed_routes scope and listed
// the whole catalog, so a model-restricted key saw every model it was never
// granted. The listing is now narrowed to the key's allowed_models.
func TestListModels_NarrowsToKeyAllowlist(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Provider{}, &model.ProviderModel{}))
	provider := model.Provider{Name: "p", DisplayName: "p", AdapterType: "openai", BaseURL: "http://upstream", Status: 1}
	require.NoError(t, db.Create(&provider).Error)
	for _, name := range []string{"gpt-4", "claude-3"} {
		require.NoError(t, db.Create(&model.ProviderModel{
			ProviderID: provider.ID, ModelName: name, ProviderModel: name, Status: 1,
		}).Error)
	}
	h := NewModelsHandler(db)

	list := func(key *model.APIKey) []string {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		if key != nil {
			c.Set("api_key", key)
		}
		h.ListModels(c)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		ids := make([]string, 0, len(resp.Data))
		for _, m := range resp.Data {
			ids = append(ids, m.ID)
		}
		return ids
	}

	// Unrestricted callers (no key, or a key without allowed_models) see the catalog.
	assert.ElementsMatch(t, []string{"gpt-4", "claude-3"}, list(nil))
	assert.ElementsMatch(t, []string{"gpt-4", "claude-3"}, list(&model.APIKey{}))

	// A restricted key sees only what it was granted — never the rest.
	assert.ElementsMatch(t, []string{"gpt-4"}, list(&model.APIKey{AllowedModels: datatypes.JSON(`["gpt-4"]`)}))
	assert.Empty(t, list(&model.APIKey{AllowedModels: datatypes.JSON(`["not-published"]`)}))
}

// Design §6.2: wildcard mapping rows are routing rules and must never be
// listed as models; what a wildcard-enabled plan pool provider may serve is
// published through its extra_config catalog instead.
func TestListModels_WildcardRowsHiddenAndCatalogExpanded(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Provider{}, &model.ProviderModel{}))

	// A plan pool with wildcard passthrough: one concrete mapping, one
	// wildcard rule, and a catalog of names that have no mapping row.
	pool := model.Provider{Name: "pool", DisplayName: "pool", AdapterType: "openai", BaseURL: "http://upstream", Status: 1,
		ExtraConfig: datatypes.JSON(`{"plan_mode":true,"wildcard_enabled":true,"catalog_models":["glm-5","qwen3-coder-plus"],"wildcard_allowlist":["glm-*","kimi-k2.5"]}`)}
	require.NoError(t, db.Create(&pool).Error)
	for _, name := range []string{"gpt-4", "*", "claude-*"} {
		require.NoError(t, db.Create(&model.ProviderModel{
			ProviderID: pool.ID, ModelName: name, ProviderModel: name, Status: 1,
		}).Error)
	}

	// A plain provider that happens to carry a catalog in extra_config: the
	// catalog is only published when wildcard passthrough is enabled.
	plain := model.Provider{Name: "plain", DisplayName: "plain", AdapterType: "openai", BaseURL: "http://upstream", Status: 1,
		ExtraConfig: datatypes.JSON(`{"catalog_models":["should-not-appear"]}`)}
	require.NoError(t, db.Create(&plain).Error)
	require.NoError(t, db.Create(&model.ProviderModel{
		ProviderID: plain.ID, ModelName: "glm-*", ProviderModel: "x", Status: 1,
	}).Error)

	h := NewModelsHandler(db)
	list := func(key *model.APIKey) []string {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		if key != nil {
			c.Set("api_key", key)
		}
		h.ListModels(c)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		ids := make([]string, 0, len(resp.Data))
		for _, m := range resp.Data {
			ids = append(ids, m.ID)
		}
		return ids
	}

	// No literal "*" / "claude-*" id; catalog + concrete allowlist names added;
	// the unpublished catalog of the plain provider left out.
	assert.ElementsMatch(t, []string{"gpt-4", "glm-5", "qwen3-coder-plus", "kimi-k2.5"}, list(nil))

	// The allowlist filter understands the same patterns RequireModel does.
	assert.ElementsMatch(t, []string{"glm-5"}, list(&model.APIKey{AllowedModels: datatypes.JSON(`["glm-*"]`)}))
	assert.ElementsMatch(t, []string{"kimi-k2.5"}, list(&model.APIKey{AllowedModels: datatypes.JSON(`["kimi-k2.5"]`)}))
	assert.ElementsMatch(t, []string{"qwen3-coder-plus"}, list(&model.APIKey{AllowedModels: datatypes.JSON(`["qwen3-*"]`)}))
	assert.Empty(t, list(&model.APIKey{AllowedModels: datatypes.JSON(`["nope-*"]`)}))
}
