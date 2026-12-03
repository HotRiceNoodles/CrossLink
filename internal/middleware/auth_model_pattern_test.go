package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"
)

// allowed_models entries may be patterns ("glm-*", "*"), so an admin can grant
// a model family without listing every model name.
func TestRequireModel_PatternAllowlist(t *testing.T) {
	cases := []struct {
		name    string
		allowed string
		model   string
		want    int
	}{
		{"prefix pattern admits the family", `["glm-*"]`, "glm-5", http.StatusOK},
		{"prefix pattern rejects another family", `["glm-*"]`, "gpt-5", http.StatusForbidden},
		{"prefix must match from the start", `["glm-*"]`, "my-glm-5", http.StatusForbidden},
		{"global star admits everything", `["*"]`, "anything-at-all", http.StatusOK},
		{"pattern coexists with exact names", `["gpt-4","glm-*"]`, "glm-4.6", http.StatusOK},
		{"exact entry still works", `["gpt-4"]`, "gpt-4", http.StatusOK},
		{"exact entry does not become a prefix", `["gpt-4"]`, "gpt-4o", http.StatusForbidden},
		{"an interior star is a literal, not a pattern", `["gl*m"]`, "glm", http.StatusForbidden},
		{"star is case-sensitive like model names", `["GLM-*"]`, "glm-5", http.StatusForbidden},
		{"empty entry grants nothing", `[""]`, "gpt-4", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := setupRouter()
			r.Use(func(c *gin.Context) {
				c.Set("api_key", &model.APIKey{AllowedModels: datatypes.JSON(tc.allowed)})
				c.Next()
			})
			r.Use(RequireModel())
			r.POST("/test", func(c *gin.Context) {
				c.JSON(200, gin.H{"ok": true})
			})

			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/test", strings.NewReader(`{"model":"`+tc.model+`"}`))
			req.Header.Set("Content-Type", "application/json")
			r.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Errorf("allowed %s, model %q: expected %d, got %d", tc.allowed, tc.model, tc.want, w.Code)
			}
		})
	}
}
