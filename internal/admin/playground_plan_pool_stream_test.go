package admin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

// pgPlanPoolRepo serves one model behind a provider that opted into the plan
// pool (extra_config plan_mode).
type pgPlanPoolRepo struct{}

func (pgPlanPoolRepo) FindByModelName(_ context.Context, name string, _ int64) ([]model.ProviderModel, error) {
	if name != "glm-5" {
		return nil, nil
	}
	return []model.ProviderModel{{
		ID: 1, ProviderID: 11, ModelName: name, ProviderModel: "glm-5", Weight: 100, Priority: 1, Status: 1,
		RoutingStrategy: "weighted_random",
		Provider: model.Provider{ID: 11, Name: "pool", Status: 1, APIKey: "provider-key",
			ExtraConfig: datatypes.JSON(`{"plan_mode":true,"plan_preset":"zhipu_coding"}`)},
	}}, nil
}

// pgPlanPoolAccounts is the pool's one enabled upstream account.
type pgPlanPoolAccounts struct{}

func (pgPlanPoolAccounts) ListActive(context.Context, int64) ([]model.ProviderAccount, error) {
	return []model.ProviderAccount{
		{ID: 7, ProviderID: 11, Name: "seven", APIKey: "acct-7", Weight: 1, Status: model.ProviderAccountActive, QuotaConfig: []byte(`{}`), ExtraHeaders: []byte(`{}`)},
	}, nil
}

// TestPlaygroundStreamChat_PlanPoolStreamReachesTheEnd drives the Playground's
// own stream path over a plan-pool account route and a real adapter. The
// upstream holds its second half back past the connect phase: a stream bound to
// anything the engine releases on connect is cut right there, and the
// Playground answers stream_interrupted after the first chunk.
func TestPlaygroundStreamChat_PlanPoolStreamReachesTheEnd(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// Not parallel: the plan-pool runtime is package state.

	const first = "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hel\"}}]}\n\n"
	const rest = "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5\",\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n" +
		"data: [DONE]\n\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, first)
		w.(http.Flusher).Flush()
		select {
		case <-time.After(150 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, rest)
	}))
	t.Cleanup(srv.Close)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&model.UsageLog{}); err != nil {
		t.Fatalf("migrate usage_logs: %v", err)
	}
	// :memory: gives every pooled connection its own database — pin one.
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}

	// This package's tests keep the production SSRF dialer (loopback is
	// blocked), so the real adapter gets a plain transport for the loopback
	// upstream instead of a package-wide TestMain opt-out.
	reg := provider.NewRegistry()
	reg.Register("pool", provider.NewOpenAICompatibleWithTransport("pool", srv.URL, 5*time.Second, &http.Transport{}))
	resolver := router.NewResolver(reg, &pgPlanPoolRepo{}, provider.NewHealthTracker(), map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	quota, affinity := router.NewAccountQuotaTracker(nil), router.NewAccountAffinity(nil)
	resolver.SetAccountPool(pgPlanPoolAccounts{}, quota, nil, affinity)
	service.SetPlanPoolRuntime(&service.PlanPoolRuntime{
		Cooldowns: router.NewAccountCooldownStore(nil, nil),
		Quota:     quota, Affinity: affinity,
	})
	t.Cleanup(func() { service.SetPlanPoolRuntime(nil) })

	h := NewPlaygroundHandler(resolver, service.NewUsageService(repository.NewUsageLogRepo(db)),
		nil, nil, nil, nil, nil)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/admin/api/playground/stream", strings.NewReader(
		`{"model":"glm-5","messages":[{"role":"user","content":"hi"}],"stream":true}`,
	))
	c.Set("org_id", int64(7))

	h.StreamChat(c)

	body := w.Body.String()
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, body)
	}
	for _, want := range []string{`"content":"hel"`, `"content":"lo"`, `"type":"usage"`, "data: [DONE]"} {
		if !strings.Contains(body, want) {
			t.Errorf("stream body lacks %s:\n%s", want, body)
		}
	}
	if strings.Contains(body, "stream_interrupted") {
		t.Errorf("stream was cut after connect:\n%s", body)
	}
}
