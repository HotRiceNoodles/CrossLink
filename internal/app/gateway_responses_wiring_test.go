package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// /v1/responses is served by the handler newGatewayResponsesHandler builds —
// the one FullSetup registers — so that handler, not a hand-built one, must
// enforce the organization's response rules the way the chat and messages
// handlers do.
func TestGatewayResponsesWiringEnforcesOrganizationResponseRules(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, stream := range []bool{false, true} {
		name := "/v1/responses/json"
		if stream {
			name = "/v1/responses/stream"
		}
		t.Run(name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			if err != nil {
				t.Fatal(err)
			}
			sqlDB, _ := db.DB()
			sqlDB.SetMaxOpenConns(1)
			defer func() { _ = sqlDB.Close() }()
			if err := db.AutoMigrate(&model.SystemSetting{}, &model.UsageLog{}); err != nil {
				t.Fatal(err)
			}
			if err := db.Exec("CREATE TABLE guardrail_rules (scope_mode TEXT DEFAULT 'all', api_key_ids TEXT, id INTEGER PRIMARY KEY, org_id INTEGER, name TEXT, type TEXT, direction TEXT, enabled BOOLEAN, config TEXT, severity TEXT, action TEXT, model_filter TEXT, version INTEGER, created_at DATETIME, updated_at DATETIME)").Error; err != nil {
				t.Fatal(err)
			}
			for key, value := range map[string]string{"guardrails_enabled": "true", "guardrails_stream_mode": "incremental"} {
				if err := db.Create(&model.SystemSetting{Key: key, Value: value}).Error; err != nil {
					t.Fatal(err)
				}
			}
			orgID := int64(7)
			rule := guardrail.GuardrailRule{ID: 1, OrgID: &orgID, Name: "组织手机号阻断", Enabled: true,
				Type: "keyword_filter", Direction: "response", Action: "block", Severity: "high", Version: 1,
				Config: datatypes.JSON(`{"blocklist":["1[3-9][0-9]{9}"],"use_regex":true}`)}
			if err := db.Create(&rule).Error; err != nil {
				t.Fatal(err)
			}
			gs := guardrail.NewGuardrailService(db, nil)
			gs.RefreshSettings(t.Context())
			registry := provider.NewRegistry()
			registry.Register("phone-fixture", &gatewayPhoneProvider{})
			resolver := router.NewResolver(registry, &gatewayPhoneModels{}, nil,
				map[router.StrategyName]router.RoutingStrategy{router.StrategyWeightedRandom: &router.WeightedRandomStrategy{}}, nil, nil, nil, nil)
			svcs := &service.Services{UsageSvc: service.NewUsageService(repository.NewUsageLogRepo(db)), ActiveTracker: service.NewActiveRequestTracker(nil)}
			infra := &Infrastructure{Resolver: resolver, Registry: registry}
			responses := newGatewayResponsesHandler(infra, svcs, gs, nil, NoopExtensions())
			r := gin.New()
			r.Use(func(c *gin.Context) { c.Set("org_id", orgID) }, middleware.GuardrailsRequest(gs, nil))
			r.POST("/v1/responses", responses.HandleResponses)
			body := `{"model":"phone-test","input":"请输出测试模板"`
			if stream {
				body += `,"stream":true`
			}
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body+`}`))
			req.Header.Set("Content-Type", "application/json")
			r.ServeHTTP(w, req)
			for deadline := time.Now().Add(200 * time.Millisecond); time.Now().Before(deadline); {
				var count int64
				db.Model(&model.UsageLog{}).Count(&count)
				if count > 0 {
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
			if !strings.Contains(w.Body.String(), "guardrail_blocked") || strings.Contains(w.Body.String(), "后文") {
				t.Fatalf("正式处理器未执行响应阻断：%d %s", w.Code, w.Body.String())
			}
			if stream && w.Header().Get("X-Guardrail-Stream-Mode") != "incremental" {
				t.Fatalf("流式路径没有走共享增量审核：%v", w.Header())
			}
		})
	}
}

// gatewayRefusingProvider answers every call with "model not found".
type gatewayRefusingProvider struct{ calls atomic.Int64 }

func (p *gatewayRefusingProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	p.calls.Add(1)
	return nil, provider.ErrorFromResponse(http.StatusNotFound,
		[]byte(`{"error":{"message":"The model 'x' does not exist","type":"invalid_request_error","code":"model_not_found"}}`), nil)
}

func (p *gatewayRefusingProvider) StreamChat(ctx context.Context, req *domain.OpenAIRequest, key string) (<-chan domain.SSEChunk, error) {
	_, err := p.Chat(ctx, req, key)
	return nil, err
}

func (*gatewayRefusingProvider) Name() string { return "refusing-fixture" }

// gatewayFailoverModels maps one model to the refusing upstream (all the
// weight, so it is always tried first) and to the phone fixture as failover.
type gatewayFailoverModels struct{}

func (*gatewayFailoverModels) FindByModelName(context.Context, string, int64) ([]model.ProviderModel, error) {
	return []model.ProviderModel{
		{ID: 1, ModelName: "failover-test", ProviderModel: "missing", Weight: 1, Status: 1, Provider: model.Provider{Name: "refusing-fixture", Status: 1}},
		{ID: 2, ModelName: "failover-test", ProviderModel: "phone-test", Status: 1, Provider: model.Provider{Name: "phone-fixture", Status: 1}},
	}, nil
}

// An upstream's deterministic failure only fails over when the handler carries
// the error classifier — the one every other fallback-engine consumer gets.
// newGatewayResponsesHandler must install it, or /v1/responses would stop at
// the first refusing upstream with a healthy one next in line.
func TestGatewayResponsesWiringCarriesTheErrorClassifier(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, stream := range []bool{false, true} {
		stream := stream
		name := "/v1/responses/json"
		if stream {
			name = "/v1/responses/stream"
		}
		t.Run(name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			if err != nil {
				t.Fatal(err)
			}
			sqlDB, _ := db.DB()
			sqlDB.SetMaxOpenConns(1)
			defer func() { _ = sqlDB.Close() }()
			if err := db.AutoMigrate(&model.UsageLog{}, &model.ErrorClassificationRule{}); err != nil {
				t.Fatal(err)
			}
			classifier := service.NewErrorClassifier(service.AdaptErrorRuleLoader(repository.NewErrorRuleRepo(db)), time.Minute)
			refusing := &gatewayRefusingProvider{}
			registry := provider.NewRegistry()
			registry.Register(refusing.Name(), refusing)
			registry.Register("phone-fixture", &gatewayPhoneProvider{})
			resolver := router.NewResolver(registry, &gatewayFailoverModels{}, nil,
				map[router.StrategyName]router.RoutingStrategy{router.StrategyWeightedRandom: &router.WeightedRandomStrategy{}}, nil, nil, nil, nil)
			svcs := &service.Services{UsageSvc: service.NewUsageService(repository.NewUsageLogRepo(db)), ActiveTracker: service.NewActiveRequestTracker(nil)}
			infra := &Infrastructure{Resolver: resolver, Registry: registry, Classifier: classifier}
			responses := newGatewayResponsesHandler(infra, svcs, nil, nil, NoopExtensions())
			r := gin.New()
			r.POST("/v1/responses", responses.HandleResponses)
			body := `{"model":"failover-test","input":"hi"}`
			if stream {
				body = `{"model":"failover-test","input":"hi","stream":true}`
			}
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("the deterministic failure did not move on to the next node: %d %s", w.Code, w.Body.String())
			}
			if refusing.calls.Load() != 1 {
				t.Fatalf("the weighted upstream is tried first, once; got %d calls", refusing.calls.Load())
			}
			// The row is filed before the database goes away: a writer cut off
			// by the cleanup reads as a lost ledger row.
			for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
				var count int64
				db.Model(&model.UsageLog{}).Count(&count)
				if count >= 1 {
					return
				}
				time.Sleep(2 * time.Millisecond)
			}
			t.Fatal("the served request was never filed")
		})
	}
}
