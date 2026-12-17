package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
)

// newCatalogEnv seeds the catalog's read scope: a platform-global provider,
// one owned by org 7 and one by org 9, with mappings that overlap on
// "shared-model". "off-model" sits on a disabled provider.
func newCatalogEnv(t *testing.T) (*ModelCatalogHandler, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Provider{}, &model.ProviderModel{}, &model.ModelCatalogEntry{}))

	org7, org9 := int64(7), int64(9)
	providers := map[string]*model.Provider{}
	for _, s := range []struct {
		name   string
		org    *int64
		status int16
	}{{"global", nil, 1}, {"own", &org7, 1}, {"other", &org9, 1}, {"off", nil, 0}} {
		p := &model.Provider{Name: s.name, DisplayName: s.name, AdapterType: "openai_compatible", BaseURL: "https://api.openai.com/v1", APIKey: "k", Status: s.status, OrgID: s.org}
		require.NoError(t, db.Create(p).Error)
		// A zero status would fall back to the column default on insert.
		if s.status == 0 {
			require.NoError(t, db.Model(p).Update("status", int16(0)).Error)
		}
		providers[s.name] = p
	}
	for _, m := range []struct {
		provider, name string
		status         int16
	}{
		{"global", "shared-model", 1}, {"global", "global-only", 1}, {"global", "*", 1},
		{"own", "shared-model", 0}, {"own", "org-model", 1},
		{"other", "secret-model", 1},
		{"off", "off-model", 1},
	} {
		pm := &model.ProviderModel{ProviderID: providers[m.provider].ID, ModelName: m.name, ProviderModel: "up-" + m.name, Weight: 1, Priority: 1, Status: m.status, RoutingStrategy: "weighted_random"}
		require.NoError(t, db.Create(pm).Error)
		if m.status == 0 {
			require.NoError(t, db.Model(pm).Update("status", int16(0)).Error)
		}
	}
	return NewModelCatalogHandler(repository.NewModelCatalogRepo(db), nil), db
}

func catalogCall(t *testing.T, h gin.HandlerFunc, orgID int64, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	c, w := newTestContext(t, method, path, body)
	setAdminContext(c, 1, 1, model.RoleAdmin)
	if orgID != 0 {
		setAdminContext(c, 2, 2, model.RoleOrgAdmin)
	}
	c.Set("org_id", orgID)
	if name := strings.Trim(strings.TrimPrefix(path, "/admin/api/model-catalog"), "/"); name != "" {
		c.Params = gin.Params{{Key: "name", Value: name}}
	}
	h(c)
	return w
}

type catalogList struct {
	Items []modelCatalogItem `json:"items"`
	Total int                `json:"total"`
}

func listCatalog(t *testing.T, h *ModelCatalogHandler, orgID int64, query string) map[string]modelCatalogItem {
	t.Helper()
	w := catalogCall(t, h.List, orgID, http.MethodGet, "/admin/api/model-catalog"+query, nil)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	var resp struct {
		Data catalogList `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	out := map[string]modelCatalogItem{}
	for _, it := range resp.Data.Items {
		out[it.ModelName] = it
	}
	require.Equal(t, len(resp.Data.Items), resp.Data.Total)
	return out
}

func TestModelCatalog_ListGroupsMappingsAndScopesToOrg(t *testing.T) {
	h, _ := newCatalogEnv(t)

	org7 := listCatalog(t, h, 7, "")
	require.Len(t, org7, 4, "own + platform-global models, wildcards excluded")
	for name, it := range org7 {
		assert.Equal(t, catalogSourceNone, it.Source, name)
		assert.Equal(t, model.CatalogLifecycleGA, it.Lifecycle, name)
		assert.Equal(t, []string{}, it.Tags, name)
	}
	shared := org7["shared-model"]
	assert.Equal(t, 2, shared.MappingCount, "one mapping on the global provider, one on the org's own")
	assert.Equal(t, 1, shared.EnabledCount, "the org's own mapping is disabled")
	assert.Equal(t, catalogStatusEnabled, shared.Status)
	require.Len(t, shared.Providers, 2)
	assert.Equal(t, "global", shared.Providers[0].Name)
	assert.True(t, shared.Providers[0].Enabled)
	assert.Equal(t, "own", shared.Providers[1].Name)
	assert.False(t, shared.Providers[1].Enabled)
	assert.NotContains(t, org7, "secret-model", "another organization's model")
	assert.Equal(t, catalogStatusDisabled, org7["off-model"].Status, "enabled mapping on a disabled provider")

	platform := listCatalog(t, h, 0, "")
	require.Len(t, platform, 5, "the platform sees every organization's models")
	assert.Contains(t, platform, "secret-model")

	// Filters: q is a case-insensitive substring of the model or display name.
	assert.Len(t, listCatalog(t, h, 0, "?q=MODEL"), 4)
	assert.Len(t, listCatalog(t, h, 0, "?q=zzz"), 0)
	assert.Len(t, listCatalog(t, h, 0, "?q=-model"), 4, "global-only does not match")
	assert.Len(t, listCatalog(t, h, 0, "?status=disabled"), 1)
	assert.Len(t, listCatalog(t, h, 0, "?lifecycle=beta"), 0)
}

func TestModelCatalog_OwnEntryOverridesPlatformEntry(t *testing.T) {
	h, _ := newCatalogEnv(t)

	// The platform admin describes the shared model and retires it: the
	// retirement date defaults to today.
	w := catalogCall(t, h.Update, 0, http.MethodPut, "/admin/api/model-catalog/shared-model",
		map[string]any{"display_name": "平台说明", "model_version": "2026-12", "lifecycle": "deprecated"})
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	it := listCatalog(t, h, 7, "")["shared-model"]
	assert.Equal(t, catalogSourcePlatform, it.Source)
	assert.Equal(t, "平台说明", it.DisplayName)
	assert.Equal(t, "2026-12", it.ModelVersion)
	assert.Equal(t, model.CatalogLifecycleDeprecated, it.Lifecycle)
	require.NotNil(t, it.DeprecatedAt)
	assert.Equal(t, time.Now().Format("2006-01-02"), *it.DeprecatedAt)

	// Org 7 overrides it in its own words; tags are trimmed and deduped and
	// the retirement date does not carry over from the platform entry.
	w = catalogCall(t, h.Update, 7, http.MethodPut, "/admin/api/model-catalog/shared-model",
		map[string]any{"display_name": "组织版", "lifecycle": "beta", "tags": []string{"a", " a ", "", "b"}})
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	org7 := listCatalog(t, h, 7, "")["shared-model"]
	assert.Equal(t, catalogSourceOrg, org7.Source)
	assert.Equal(t, "组织版", org7.DisplayName)
	assert.Equal(t, model.CatalogLifecycleBeta, org7.Lifecycle)
	assert.Nil(t, org7.DeprecatedAt)
	assert.Equal(t, []string{"a", "b"}, org7.Tags)
	// An empty input clears the version the platform entry had.
	assert.Equal(t, "", org7.ModelVersion)

	// Nobody else's view moved.
	assert.Equal(t, "平台说明", listCatalog(t, h, 0, "")["shared-model"].DisplayName)
	assert.Equal(t, "平台说明", listCatalog(t, h, 9, "")["shared-model"].DisplayName)

	// Deleting the own entry lets the platform's show through again.
	w = catalogCall(t, h.Delete, 7, http.MethodDelete, "/admin/api/model-catalog/shared-model", nil)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	it = listCatalog(t, h, 7, "")["shared-model"]
	assert.Equal(t, catalogSourcePlatform, it.Source)
	assert.Equal(t, "平台说明", it.DisplayName)
	w = catalogCall(t, h.Delete, 7, http.MethodDelete, "/admin/api/model-catalog/shared-model", nil)
	assert.Equal(t, http.StatusNotFound, w.Code, "nothing of one's own left to delete")
}

// The platform admin's own entry is the platform entry: labelled as such on
// the way out, replaceable and deletable, with nothing above it to fall back
// to.
func TestModelCatalog_PlatformAdminManagesPlatformEntry(t *testing.T) {
	h, _ := newCatalogEnv(t)
	const path = "/admin/api/model-catalog/global-only"

	w := catalogCall(t, h.Update, 0, http.MethodPut, path, map[string]any{"display_name": "平台条目"})
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	var resp struct {
		Data modelCatalogItem `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, catalogSourcePlatform, resp.Data.Source)
	assert.Equal(t, "平台条目", resp.Data.DisplayName)
	assert.Equal(t, catalogSourcePlatform, listCatalog(t, h, 0, "")["global-only"].Source, "in the platform's own list")

	// An organization's entry outlives the platform's.
	w = catalogCall(t, h.Update, 7, http.MethodPut, path, map[string]any{"display_name": "组织版"})
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	w = catalogCall(t, h.Delete, 0, http.MethodDelete, path, nil)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	org7 := listCatalog(t, h, 7, "")["global-only"]
	assert.Equal(t, catalogSourceOrg, org7.Source)
	assert.Equal(t, "组织版", org7.DisplayName)
	for _, org := range []int64{0, 9} {
		it := listCatalog(t, h, org, "")["global-only"]
		assert.Equal(t, catalogSourceNone, it.Source, "org %d", org)
		assert.Empty(t, it.DisplayName, "org %d", org)
	}
	w = catalogCall(t, h.Delete, 0, http.MethodDelete, path, nil)
	assert.Equal(t, http.StatusNotFound, w.Code, "nothing of the platform's left to delete")
}

func TestModelCatalog_Rejects(t *testing.T) {
	h, _ := newCatalogEnv(t)
	ok := map[string]any{"display_name": "x"}
	manyTags := make([]string, model.MaxCatalogTags+1)
	for i := range manyTags {
		manyTags[i] = fmt.Sprintf("tag-%d", i)
	}

	cases := []struct {
		name   string
		org    int64
		model  string
		body   any
		status int
		code   string
	}{
		{"unknown model", 7, "nope", ok, http.StatusNotFound, "model_not_found"},
		{"another organization's model", 7, "secret-model", ok, http.StatusNotFound, "model_not_found"},
		{"wildcard is not a model", 0, "*", ok, http.StatusNotFound, "model_not_found"},
		{"bad lifecycle", 0, "shared-model", map[string]any{"lifecycle": "retired"}, http.StatusBadRequest, ErrInvalidRequest},
		{"bad retirement date", 0, "shared-model", map[string]any{"lifecycle": "deprecated", "deprecated_at": "2026/12/01"}, http.StatusBadRequest, ErrInvalidRequest},
		{"display name too long", 0, "shared-model", map[string]any{"display_name": string(make([]byte, model.MaxCatalogDisplayName+1))}, http.StatusBadRequest, ErrInvalidRequest},
		{"too many tags", 0, "shared-model", map[string]any{"tags": manyTags}, http.StatusBadRequest, ErrInvalidRequest},
		{"not json", 0, "shared-model", "", http.StatusBadRequest, ErrInvalidRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := catalogCall(t, h.Update, tc.org, http.MethodPut, "/admin/api/model-catalog/"+tc.model, tc.body)
			require.Equal(t, tc.status, w.Code, "body=%s", w.Body.String())
			assert.Contains(t, w.Body.String(), tc.code)
		})
	}
	// Deleting a model that is not live is refused as well.
	w := catalogCall(t, h.Delete, 7, http.MethodDelete, "/admin/api/model-catalog/secret-model", nil)
	assert.Equal(t, http.StatusNotFound, w.Code)
}
