package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// rerouteMiddlewareService builds a guardrail service over an in-memory DB
// with the given rules (keyword_filter over "danger") and settings.
func rerouteMiddlewareService(t *testing.T, settings map[string]string, rules ...guardrail.GuardrailRule) *guardrail.GuardrailService {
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
	if err := db.Exec("CREATE TABLE provider_models (model_name TEXT, extra_config TEXT)").Error; err != nil {
		t.Fatal(err)
	}
	for _, rule := range rules {
		if err := db.Create(&rule).Error; err != nil {
			t.Fatal(err)
		}
	}
	for key, value := range settings {
		if err := db.Create(&model.SystemSetting{Key: key, Value: value}).Error; err != nil {
			t.Fatal(err)
		}
	}
	svc := guardrail.NewGuardrailService(db, nil)
	svc.RefreshSettings(t.Context())
	return svc
}

func rerouteRule(direction, severity string, id int64) guardrail.GuardrailRule {
	return guardrail.GuardrailRule{
		ID: id, Version: 1, Name: "reroute-keyword", Enabled: true,
		Type: "keyword_filter", Direction: direction, Severity: severity,
		Action: "reroute_internal", Config: datatypes.JSON(`{"blocklist":["danger"]}`),
	}
}

// The action fires: the downstream handler must see the zone pin and the
// routing-attribution gin keys the usage row persists.
func TestGuardrailRerouteInternalPinsZone(t *testing.T) {
	svc := rerouteMiddlewareService(t, map[string]string{"guardrails_enabled": "true"},
		rerouteRule("request", "high", 1))
	r := gin.New()
	r.Use(GuardrailsRequest(svc, nil))
	seen := false
	r.POST("/v1/chat/completions", func(c *gin.Context) {
		seen = true
		zone, ruleID, rule := router.ZonePinFrom(c.Request.Context())
		if zone != model.ComputeZoneInternalOwned || ruleID != 0 || rule != "guardrail:reroute-keyword" {
			t.Fatalf("zone pin = (%q,%d,%q)", zone, ruleID, rule)
		}
		if !c.GetBool("guardrail_triggered") || c.GetString("guardrail_rule") != "reroute-keyword" {
			t.Fatalf("guardrail keys = %v %q", c.GetBool("guardrail_triggered"), c.GetString("guardrail_rule"))
		}
		if v, ok := c.Get("routing_rule_id"); !ok || v.(int64) != 0 {
			t.Fatalf("routing_rule_id = %v", v)
		}
		if c.GetString("routing_rule_name") != "guardrail:reroute-keyword" || c.GetString("routing_zone") != model.ComputeZoneInternalOwned {
			t.Fatalf("routing keys = %q %q", c.GetString("routing_rule_name"), c.GetString("routing_zone"))
		}
		if got := c.Writer.Header().Get("X-Guardrail-Action"); got != "reroute_internal" {
			t.Fatalf("X-Guardrail-Action = %q", got)
		}
		c.String(http.StatusOK, "ok")
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"danger ahead"}]}`))
	req.Header.Set("Content-Type", "application/json")
	out := httptest.NewRecorder()
	r.ServeHTTP(out, req)
	if !seen || out.Code != http.StatusOK {
		t.Fatalf("handler not reached or wrong status: seen=%v code=%d %s", seen, out.Code, out.Body.String())
	}
}

// A later blocking rule still wins: reroute decision recorded, block returns
// exactly as today, and the block response must not reach the handler.
func TestGuardrailRerouteThenBlockStaysBlocked(t *testing.T) {
	block := guardrail.GuardrailRule{
		ID: 2, Version: 1, Name: "block-keyword", Enabled: true,
		Type: "keyword_filter", Direction: "request", Severity: "low",
		Action: "block", Config: datatypes.JSON(`{"blocklist":["danger"]}`),
	}
	svc := rerouteMiddlewareService(t, map[string]string{"guardrails_enabled": "true"},
		rerouteRule("request", "high", 1), block)
	r := gin.New()
	r.Use(GuardrailsRequest(svc, nil))
	reached := false
	r.POST("/v1/chat/completions", func(c *gin.Context) {
		reached = true
		c.String(http.StatusOK, "ok")
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"danger ahead"}]}`))
	req.Header.Set("Content-Type", "application/json")
	out := httptest.NewRecorder()
	r.ServeHTTP(out, req)
	if reached {
		t.Fatal("blocked request reached the downstream handler")
	}
	if out.Code != http.StatusBadRequest || !strings.Contains(out.Body.String(), "guardrail_blocked") {
		t.Fatalf("expected 400 guardrail_blocked, got %d %s", out.Code, out.Body.String())
	}
}

// Shadow mode degrades reroute to log: recorded, but nothing is pinned.
func TestGuardrailRerouteLogOnlyPinsNothing(t *testing.T) {
	svc := rerouteMiddlewareService(t, map[string]string{"guardrails_enabled": "true", "guardrails_log_only": "true"},
		rerouteRule("request", "high", 1))
	r := gin.New()
	r.Use(GuardrailsRequest(svc, nil))
	r.POST("/v1/chat/completions", func(c *gin.Context) {
		if zone, _, _ := router.ZonePinFrom(c.Request.Context()); zone != "" {
			t.Fatalf("log-only mode pinned the zone to %q", zone)
		}
		if _, ok := c.Get("routing_zone"); ok {
			t.Fatal("log-only mode set the routing_zone key")
		}
		if got := c.Writer.Header().Get("X-Guardrail-Action"); got == "reroute_internal" {
			t.Fatal("log-only mode advertised a reroute header")
		}
		if !c.GetBool("guardrail_triggered") {
			t.Fatal("log hit should still mark guardrail_triggered")
		}
		c.String(http.StatusOK, "ok")
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"danger ahead"}]}`))
	req.Header.Set("Content-Type", "application/json")
	out := httptest.NewRecorder()
	r.ServeHTTP(out, req)
	if out.Code != http.StatusOK {
		t.Fatalf("status = %d %s", out.Code, out.Body.String())
	}
}

// A response-direction-only rule never reroutes a request-direction check.
func TestGuardrailRerouteResponseDirectionIgnored(t *testing.T) {
	svc := rerouteMiddlewareService(t, map[string]string{"guardrails_enabled": "true"},
		rerouteRule("response", "high", 1))
	r := gin.New()
	r.Use(GuardrailsRequest(svc, nil))
	r.POST("/v1/chat/completions", func(c *gin.Context) {
		if zone, _, _ := router.ZonePinFrom(c.Request.Context()); zone != "" {
			t.Fatalf("response-direction rule pinned the zone to %q", zone)
		}
		if c.GetBool("guardrail_triggered") {
			t.Fatal("response-direction rule should not fire on the request")
		}
		c.String(http.StatusOK, "ok")
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"danger ahead"}]}`))
	req.Header.Set("Content-Type", "application/json")
	out := httptest.NewRecorder()
	r.ServeHTTP(out, req)
	if out.Code != http.StatusOK {
		t.Fatalf("status = %d %s", out.Code, out.Body.String())
	}
}

// Guardrails disabled: the request is untouched.
func TestGuardrailDisabledLeavesRequestUntouched(t *testing.T) {
	svc := rerouteMiddlewareService(t, nil, rerouteRule("request", "high", 1))
	r := gin.New()
	r.Use(GuardrailsRequest(svc, nil))
	r.POST("/v1/chat/completions", func(c *gin.Context) {
		if zone, _, _ := router.ZonePinFrom(c.Request.Context()); zone != "" {
			t.Fatalf("disabled guardrail pinned the zone to %q", zone)
		}
		if _, ok := c.Get("guardrail_triggered"); ok {
			t.Fatal("disabled guardrail set guardrail_triggered")
		}
		c.String(http.StatusOK, "ok")
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"danger ahead"}]}`))
	req.Header.Set("Content-Type", "application/json")
	out := httptest.NewRecorder()
	r.ServeHTTP(out, req)
	if out.Code != http.StatusOK {
		t.Fatalf("status = %d %s", out.Code, out.Body.String())
	}
}
