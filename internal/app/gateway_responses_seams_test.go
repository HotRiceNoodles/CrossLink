package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type gatewayRecordingObserver struct {
	mu  sync.Mutex
	obs []domain.ToolObservation
}

func (o *gatewayRecordingObserver) Observe(obs domain.ToolObservation) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.obs = append(o.obs, obs)
}

func (o *gatewayRecordingObserver) seen() []domain.ToolObservation {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]domain.ToolObservation(nil), o.obs...)
}

// gatewaySeamModels maps the phone fixture with an RPM cap on the mapping, so
// the per-(provider, model) dispatch counters have a dimension to count.
type gatewaySeamModels struct{}

func (*gatewaySeamModels) FindByModelName(context.Context, string, int64) ([]model.ProviderModel, error) {
	return []model.ProviderModel{{
		ID: 1, ModelName: "phone-test", ProviderModel: "phone-test", Weight: 1, Status: 1,
		ExtraConfig: datatypes.JSON(`{"rpm":50}`), Provider: model.Provider{Name: "phone-fixture", Status: 1},
	}}, nil
}

// What only a commercial edition has reaches the /v1/responses handler
// through seams the gateway constructor must install. The toolset observer
// and the Redis client behind the dispatch counters moved into this
// repository together with the handler, and nothing else exercises them: drop
// either line of newGatewayResponsesHandler and that edition silently loses
// the feature on this endpoint.
func TestGatewayResponsesWiringInstallsTheEditionSeams(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	defer func() { _ = sqlDB.Close() }()
	if err := db.AutoMigrate(&model.UsageLog{}); err != nil {
		t.Fatal(err)
	}
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: time.Second})
	t.Cleanup(func() { _ = rdb.Close() })

	observer := &gatewayRecordingObserver{}
	ext := NoopExtensions()
	ext.ToolObserver = observer
	registry := provider.NewRegistry()
	registry.Register("phone-fixture", &gatewayPhoneProvider{})
	resolver := router.NewResolver(registry, &gatewaySeamModels{}, nil,
		map[router.StrategyName]router.RoutingStrategy{router.StrategyWeightedRandom: &router.WeightedRandomStrategy{}}, nil, nil, nil, nil)
	svcs := &service.Services{UsageSvc: service.NewUsageService(repository.NewUsageLogRepo(db)), ActiveTracker: service.NewActiveRequestTracker(nil)}
	infra := &Infrastructure{Resolver: resolver, Registry: registry}
	responses := newGatewayResponsesHandler(infra, svcs, nil, rdb, ext)

	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key", &model.APIKey{ID: 7}) })
	r.POST("/v1/responses", responses.HandleResponses)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"phone-test","input":"hi","tools":[{"type":"function","name":"lookup","description":"find it","parameters":{"type":"object"}}]}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	for deadline := time.Now().Add(200 * time.Millisecond); time.Now().Before(deadline); {
		var count int64
		db.Model(&model.UsageLog{}).Count(&count)
		if count > 0 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	// The toolset observer: the observation the commercial collector needs.
	seen := observer.seen()
	require.Len(t, seen, 1, "the observer hears about the request's declared tools")
	assert.Equal(t, int64(7), seen[0].APIKeyID)
	assert.Equal(t, "proxy", seen[0].Source)
	require.Len(t, seen[0].Declared, 1)
	assert.Equal(t, "lookup", seen[0].Declared[0].Name)

	// The dispatch counters: this dispatch was counted against the mapping's cap.
	counted := false
	for _, key := range mr.Keys() {
		if strings.HasPrefix(key, "guard:rpm:phone-fixture:phone-test:") {
			counted = true
		}
	}
	assert.True(t, counted, "keys in redis: %v", mr.Keys())
}
