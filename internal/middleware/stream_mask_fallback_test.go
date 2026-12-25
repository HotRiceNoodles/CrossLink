package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// windowModeService is a guardrail service streaming in window mode (the
// default), with one enabled keyword rule for the response direction that
// acts with the given action.
func windowModeService(t *testing.T, action string) *guardrail.GuardrailService {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.SystemSetting{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE TABLE guardrail_rules (scope_mode TEXT DEFAULT 'all', api_key_ids TEXT, id INTEGER PRIMARY KEY, org_id INTEGER, name TEXT, type TEXT, direction TEXT, enabled BOOLEAN, config TEXT, severity TEXT, action TEXT, model_filter TEXT, version INTEGER, created_at DATETIME, updated_at DATETIME)").Error; err != nil {
		t.Fatal(err)
	}
	rule := guardrail.GuardrailRule{ID: 1, Version: 1, Name: "secrets", Enabled: true, Type: "keyword_filter", Direction: "response", Severity: "high", Action: action, Config: datatypes.JSON(`{"blocklist":["SECRET"]}`)}
	if err := db.Create(&rule).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.SystemSetting{Key: "guardrails_enabled", Value: "true"}).Error; err != nil {
		t.Fatal(err)
	}
	svc := guardrail.NewGuardrailService(db, nil)
	svc.RefreshSettings(t.Context())
	if svc.StreamMode() != "window" {
		t.Fatalf("fixture must stream in window mode, got %q", svc.StreamMode())
	}
	return svc
}

// A mask rule cannot be honoured in window mode — the chunks are with the
// client before the check that reads them — and used to be treated as a
// pass there: under the default mode, mask rules did nothing on streamed
// output. The request middleware now marks such a response, and everything
// that asks StreamModeFor (the stream wrappers, the check's coverage, the
// handlers) sees strict mode for it.
func TestGuardrailsRequest_MaskRuleTakesAStreamOutOfWindowMode(t *testing.T) {
	svc := windowModeService(t, "mask")
	for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses", "/admin/api/playground/stream", "/admin/api/playground/responses"} {
		t.Run(path, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			r := gin.New()
			r.Use(GuardrailsRequest(svc, nil))
			r.POST(path, func(c *gin.Context) {
				marked := c.Request.Context().Value(guardrail.CtxKeyStrictStream) == true
				_, _ = c.Writer.WriteString("mode=" + svc.StreamModeFor(c.Request.Context()) + " marked=" + map[bool]string{true: "true", false: "false"}[marked])
			})
			out := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"test","stream":true,"messages":[{"role":"user","content":"a plain question"}],"input":"a plain question"}`))
			req.Header.Set("Content-Type", "application/json")
			r.ServeHTTP(out, req)

			if out.Code != http.StatusOK || out.Body.String() != "mode=strict marked=true" {
				t.Fatalf("stream with a mask rule: %d %q", out.Code, out.Body.String())
			}
			if out.Header().Get("X-Guardrail-Stream-Mode") != "strict" || out.Header().Get("X-Guardrail-Stream-Fallback") != "mask_rule" {
				t.Fatalf("the client is not told why the response is checked as a whole: %v", out.Header())
			}
		})
	}

	// The configuration is not changed: a non-stream request, and a stream
	// without a mask rule, stay in window mode.
	t.Run("a blocking rule leaves the stream in window mode", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		svc := windowModeService(t, "block")
		r := gin.New()
		r.Use(GuardrailsRequest(svc, nil))
		r.POST("/v1/chat/completions", func(c *gin.Context) {
			_, _ = c.Writer.WriteString("mode=" + svc.StreamModeFor(c.Request.Context()))
		})
		out := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test","stream":true,"messages":[{"role":"user","content":"a plain question"}]}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(out, req)
		if out.Code != http.StatusOK || out.Body.String() != "mode=window" || out.Header().Get("X-Guardrail-Stream-Fallback") != "" {
			t.Fatalf("%d %q %v", out.Code, out.Body.String(), out.Header())
		}
	})
	t.Run("a non-stream response keeps its own masking path", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		svc := windowModeService(t, "mask")
		r := gin.New()
		r.Use(GuardrailsRequest(svc, nil))
		r.POST("/v1/chat/completions", func(c *gin.Context) {
			_, _ = c.Writer.WriteString("mode=" + svc.StreamModeFor(c.Request.Context()))
		})
		out := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test","messages":[{"role":"user","content":"a plain question"}]}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(out, req)
		if out.Code != http.StatusOK || out.Body.String() != "mode=window" {
			t.Fatalf("%d %q", out.Code, out.Body.String())
		}
	})
}
