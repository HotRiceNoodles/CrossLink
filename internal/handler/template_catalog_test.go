package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupCatalogDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.PromptTemplate{}))
	return db
}

func TestTemplateCatalog_ListReturnsMetadataOnly(t *testing.T) {
	t.Parallel()
	db := setupCatalogDB(t)
	require.NoError(t, db.Create(&model.PromptTemplate{
		Name: "summarize", Description: "Summarize text",
		SystemPrompt:    "SECRET IP PROMPT — must not leak",
		FewShot:         datatypes.JSON([]byte(`[{"role":"user","content":"secret example"}]`)),
		VariablesSchema: datatypes.JSON([]byte(`[{"name":"lang","type":"string","required":true},{"name":"max_words","type":"number","required":false,"default":200}]`)),
		TargetFormat:    "auto", Status: 1,
	}).Error)
	require.NoError(t, db.Create(&model.PromptTemplate{
		Name: "disabled-one", SystemPrompt: "x", TargetFormat: "auto", Status: 1,
	}).Error)
	db.Model(&model.PromptTemplate{}).Where("name = ?", "disabled-one").Update("status", 0)

	h := NewTemplateCatalogHandler(db)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/templates", nil)
	h.List(c)

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	var resp struct {
		Data []map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Data, 1, "only active templates, disabled excluded")
	entry := resp.Data[0]
	assert.Equal(t, "summarize", entry["name"])
	assert.Equal(t, "Summarize text", entry["description"])

	// Security: system_prompt content + few_shot must NOT be exposed (IP stays server-side).
	assert.NotContains(t, entry, "system_prompt", "system_prompt must not leak to consumers")
	assert.NotContains(t, entry, "few_shot", "few_shot must not leak")
	assert.NotContains(t, w.Body.String(), "SECRET IP PROMPT", "prompt content must not appear anywhere")

	// Variables schema surfaced for callers.
	vars, ok := entry["variables"].([]any)
	require.True(t, ok)
	require.Len(t, vars, 1) // only the required var; optional-with-default handled in impl
	first := vars[0].(map[string]any)
	assert.Equal(t, "lang", first["name"])

	// curl example present and references the template name.
	example, _ := entry["example"].(string)
	assert.Contains(t, example, "summarize")
	assert.Contains(t, example, "x_context")
}

// Audit #27: the catalog filters by org_id, but /v1/templates used to run
// without OrgResolve — and Auth alone never writes org_id — so the filter saw
// 0 ("no filter") and any key holder listed every tenant's templates. For an
// API key, 0 must mean "nothing of any org", never "every org".
func TestTemplateCatalog_ListNarrowsToTheCaller(t *testing.T) {
	t.Parallel()
	db := setupCatalogDB(t)
	org7, org8 := int64(7), int64(8)
	for _, tpl := range []model.PromptTemplate{
		{Name: "global", SystemPrompt: "x", TargetFormat: "auto", Status: 1},
		{Name: "org-seven", SystemPrompt: "x", TargetFormat: "auto", Status: 1, OrgID: &org7},
		{Name: "org-eight", SystemPrompt: "x", TargetFormat: "auto", Status: 1, OrgID: &org8},
	} {
		require.NoError(t, db.Create(&tpl).Error)
	}
	h := NewTemplateCatalogHandler(db)

	// Same wiring as the usageGroup in internal/app (Auth → OrgResolve →
	// handler). Auth itself is replaced by seeding the identity it would set.
	list := func(key *model.APIKey) []string {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			if key != nil {
				c.Set("api_key", key)
			}
		})
		r.Use(middleware.OrgResolve())
		r.GET("/v1/templates", h.List)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/templates", nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			Data []struct {
				Name string `json:"name"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		names := make([]string, 0, len(resp.Data))
		for _, tpl := range resp.Data {
			names = append(names, tpl.Name)
		}
		return names
	}

	for _, tc := range []struct {
		name string
		key  *model.APIKey
		want []string
	}{
		{"an org key lists global templates and its org's", &model.APIKey{OrgID: &org7}, []string{"global", "org-seven"}},
		{"an org-less key can use global templates only and lists only those", &model.APIKey{}, []string{"global"}},
		{"the config auth key is a root credential", nil, []string{"global", "org-seven", "org-eight"}},
	} {
		assert.ElementsMatch(t, tc.want, list(tc.key), tc.name)
	}
}
