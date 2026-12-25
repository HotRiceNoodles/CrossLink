package handler

// Round-11 finding 4 regressions: /v1/responses GENERATION (not just replay)
// must detect decoded tool arguments and mask them field-safely, and an
// idempotent replay rejected by current policy must never re-execute the
// upstream operation; a mask-action replay is re-masked and served.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type respRetestProvider struct {
	name  string
	calls int
	args  string             // tool-call arguments the fake upstream returns
	text  string             // plain content alternative
	usage domain.OpenAIUsage // reported when set; zero value = the upstream reports no usage
}

func (p *respRetestProvider) Name() string { return p.name }
func (p *respRetestProvider) Chat(_ context.Context, _ *domain.OpenAIRequest, _ string) (*domain.OpenAIResponse, error) {
	p.calls++
	msg := domain.OpenAIMessage{Role: "assistant"}
	if p.args != "" {
		msg.ToolCalls = []domain.OpenAIToolCall{{
			ID: "c1", Type: "function",
			Function: domain.OpenAIFunctionCall{Name: "send", Arguments: p.args},
		}}
	} else {
		msg.Content = p.text
	}
	return &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: msg}}, Usage: p.usage}, nil
}
func (p *respRetestProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	return nil, nil
}

type respRetestModelRepo struct{}

func (m *respRetestModelRepo) FindByModelName(_ context.Context, name string, _ int64) ([]model.ProviderModel, error) {
	if name != "test-model" {
		return nil, nil
	}
	return []model.ProviderModel{{
		ID: 1, ModelName: name, ProviderModel: "fake-model", Weight: 100, Priority: 1, Status: 1,
		Provider: model.Provider{Name: "fake", Status: 1},
	}}, nil
}

func TestCodexRetestResponsesGenerationBlocksDecodedToolArgs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, _, svc := respRetestHandlerParts(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	p := &respRetestProvider{name: "fake", args: `{"value":"SE\u0043RET"}`}
	h := newRespRetestHandler(t, db, svc, nil, p)
	w := respRetestPost(t, h, "")
	if p.calls != 1 {
		t.Fatalf("expected one upstream generation, got %d", p.calls)
	}
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "guardrail_blocked") {
		t.Fatalf("decoded tool arguments bypassed responses generation block: %d %s", w.Code, w.Body.String())
	}
}

func TestCodexRetestResponsesGenerationMasksDecodedToolArgs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, _, svc := respRetestHandlerParts(t, "credential_detection", "mask", `{}`)
	escapedCred := `{"value":"sk_liv\u0065_` + strings.Repeat("a", 30) + `"}` // decodes to sk_live_aaa…
	p := &respRetestProvider{name: "fake", args: escapedCred}
	h := newRespRetestHandler(t, db, svc, nil, p)
	w := respRetestPost(t, h, "")
	if w.Code != http.StatusOK {
		t.Fatalf("responses generation mask path failed: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "sk_live_") || strings.Contains(w.Body.String(), "sk_liv") {
		t.Fatalf("decoded credential survived responses masking: %s", w.Body.String())
	}
	var resp struct {
		Output []struct {
			Type      string `json:"type"`
			Arguments string `json:"arguments"`
		} `json:"output"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("masked responses body is not valid JSON: %v", err)
	}
	for _, item := range resp.Output {
		if item.Type == "function_call" && !json.Valid([]byte(item.Arguments)) {
			t.Fatalf("masked function_call arguments invalid JSON: %s", item.Arguments)
		}
	}
}

func TestCodexRetestResponsesIdemReplayRejectsWithoutReexec(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, mr, svc := respRetestHandlerParts(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	idem := service.NewIdempotencyCache(rdb)
	cached := []byte(`{"output":[{"type":"function_call","arguments":"{\"value\":\"SE\u0043RET\"}"}]}`)
	if err := idem.Set(t.Context(), 42, "resp-key", &service.CachedResponse{StatusCode: http.StatusOK, Body: cached}); err != nil {
		t.Fatal(err)
	}
	p := &respRetestProvider{name: "fake", text: "regenerated"}
	h := newRespRetestHandler(t, db, svc, idem, p)
	w := respRetestPost(t, h, "resp-key")
	if p.calls != 0 {
		t.Fatalf("responses idempotent replay re-executed upstream %d times under changed policy", p.calls)
	}
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "guardrail_blocked") {
		t.Fatalf("policy-rejected responses replay must reply 400, got %d %s", w.Code, w.Body.String())
	}
}

func TestCodexRetestResponsesIdemReplayMasksAndServes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, mr, svc := respRetestHandlerParts(t, "credential_detection", "mask", `{}`)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	idem := service.NewIdempotencyCache(rdb)
	secret := "sk_live_" + strings.Repeat("a", 30)
	cached := []byte(`{"output":[{"type":"message","content":[{"type":"output_text","text":"` + secret + `"}]}]}`)
	if err := idem.Set(t.Context(), 42, "resp-mask-key", &service.CachedResponse{StatusCode: http.StatusOK, Body: cached}); err != nil {
		t.Fatal(err)
	}
	p := &respRetestProvider{name: "fake", text: "regenerated"}
	h := newRespRetestHandler(t, db, svc, idem, p)
	w := respRetestPost(t, h, "resp-mask-key")
	if p.calls != 0 {
		t.Fatalf("mask replay must not re-execute upstream, got %d calls", p.calls)
	}
	if w.Code != http.StatusOK {
		t.Fatalf("mask-action replay should be served masked, got %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), secret) {
		t.Fatalf("mask replay leaked original credential: %s", w.Body.String())
	}
}

func respRetestHandlerParts(t *testing.T, ruleType, action, config string) (*gorm.DB, *miniredis.Miniredis, *guardrail.GuardrailService) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.UsageLog{}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"CREATE TABLE system_settings (key TEXT, value TEXT)",
		"INSERT INTO system_settings VALUES ('guardrails_enabled','true')",
		"CREATE TABLE guardrail_rules (scope_mode TEXT DEFAULT 'all', api_key_ids TEXT, id INTEGER PRIMARY KEY, name TEXT, type TEXT, direction TEXT, enabled BOOLEAN, config TEXT, severity TEXT, action TEXT)",
		"INSERT INTO guardrail_rules (id,name,type,direction,enabled,config,severity,action) VALUES (1,'synthetic',?,'response',true,?,'high',?)",
	} {
		if err := db.Exec(stmt, ruleType, config, action).Error; err != nil {
			t.Fatal(err)
		}
	}
	gs := guardrail.NewGuardrailService(db, nil)
	gs.SetStreamMode("window")
	gs.RefreshSettings(t.Context())
	mr := miniredis.RunT(t)
	return db, mr, gs
}

func newRespRetestHandler(t *testing.T, db *gorm.DB, gs *guardrail.GuardrailService, idem *service.IdempotencyCache, p provider.Provider) *ResponsesHandler {
	t.Helper()
	reg := provider.NewRegistry()
	reg.Register("fake", p)
	resolver := router.NewResolver(reg, &respRetestModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	h := NewResponsesHandler(resolver, service.NewUsageService(repository.NewUsageLogRepo(db)), nil, nil, nil, idem, nil)
	h.SetGuardrailSvc(gs)
	return h
}

func respRetestPost(t *testing.T, h *ResponsesHandler, idemKey string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("api_key", &model.APIKey{ID: 42})
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", io.LimitReader(strings.NewReader(`{"model":"test-model","input":"hi"}`), 1<<20))
	if idemKey != "" {
		c.Request.Header.Set("X-Idempotency-Key", idemKey)
	}
	h.HandleResponses(c)
	return w
}
