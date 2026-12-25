package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bytes"
	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

func codexResponsesService(t *testing.T, mask bool) *guardrail.GuardrailService {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	t.Cleanup(func() { _ = sqlDB.Close() })
	for _, stmt := range []string{
		"CREATE TABLE system_settings (key TEXT, value TEXT)",
		"INSERT INTO system_settings VALUES ('guardrails_enabled','true'),('guardrails_stream_mode','strict')",
		"CREATE TABLE guardrail_rules (scope_mode TEXT DEFAULT 'all', api_key_ids TEXT, id INTEGER PRIMARY KEY, name TEXT, type TEXT, direction TEXT, enabled BOOLEAN, config TEXT, severity TEXT, action TEXT)",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	typ, action, cfg := "keyword_filter", "block", `{"blocklist":["SECRET"]}`
	if mask {
		typ, action, cfg = "credential_detection", "mask", `{}`
	}
	if err := db.Exec("INSERT INTO guardrail_rules (id,name,type,direction,enabled,config,severity,action) VALUES (1,'synthetic',?,'response',true,?,'high',?)", typ, cfg, action).Error; err != nil {
		t.Fatal(err)
	}
	svc := guardrail.NewGuardrailService(db, nil)
	svc.RefreshSettings(t.Context())
	return svc
}

func TestCodexAcceptanceResponsesIdempotentReplayUsesCurrentPolicy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := codexResponsesService(t, false)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()
	cache := service.NewIdempotencyCache(rdb)
	body := []byte(`{"output":[{"type":"message","content":[{"type":"output_text","text":"SECRET"}]}]}`)
	if err := cache.Set(t.Context(), 0, "same", &service.CachedResponse{StatusCode: 200, Body: body}); err != nil {
		t.Fatal(err)
	}
	h := &ResponsesHandler{guardrailSvc: svc, idemCache: cache}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"synthetic","input":"hello"}`))
	c.Request.Header.Set("X-Idempotency-Key", "same")
	h.HandleResponses(c)
	if strings.Contains(w.Body.String(), "SECRET") {
		t.Fatalf("idempotent Responses replay bypassed current policy: %s", w.Body.String())
	}
}

func TestCodexAcceptanceResponsesRawChecksCompletedOnlyContent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := codexResponsesService(t, false)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	sse := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"SECRET\"}]}]}}\n\n"
	if err := streamRawGuarded(c, strings.NewReader(sse), nil, "synthetic", newResponsesStreamGate(svc, "", 1, 1, 1)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(w.Body.String(), "SECRET") || !strings.Contains(w.Body.String(), "guardrail_blocked") {
		t.Fatalf("completed payload bypassed strict Responses gate: %s", w.Body.String())
	}
}

func TestCodexAcceptanceResponsesRawMaskReleasesRewrittenEvents(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := codexResponsesService(t, true)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	secret := "sk-" + strings.Repeat("a", 30)
	// A whole stream: one that ended without its terminal event is reported
	// as broken off (responsesRelayEndOfStream), mask or no mask.
	sse := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"i1\",\"delta\":\"" + secret + "\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"status\":\"completed\",\"output\":[]}}\n\n"
	if err := streamRawGuarded(c, strings.NewReader(sse), nil, "synthetic", newResponsesStreamGate(svc, "", 1, 1, 1)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(w.Body.String(), secret) {
		t.Fatalf("strict Responses stream released original mask-action payload: %s", w.Body.String())
	}
}
