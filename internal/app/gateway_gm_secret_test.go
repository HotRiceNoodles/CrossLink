package app

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/secret"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// A provider secret stored under GM (SM4, enc2://) on the gateway request
// path. The route resolver turns it back into the plaintext key before the
// adapter sees it, and drops the route rather than handing on a value it
// cannot open — which is what a deployment sees after an un-migrated rollback
// to standard mode (docs/gm-deployment-guide.md §4.3).

// keyCapturingProvider records the key the gateway hands its adapter.
type keyCapturingProvider struct{ got chan string }

func (*keyCapturingProvider) Name() string { return "key-capture" }
func (p *keyCapturingProvider) Chat(_ context.Context, _ *domain.OpenAIRequest, key string) (*domain.OpenAIResponse, error) {
	p.got <- key
	return &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}}}, nil
}
func (*keyCapturingProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	return nil, errors.New("streaming is not part of this fixture")
}

// keyGiven is the key the gateway handed the adapter, or "" if it never ran.
func (p *keyCapturingProvider) keyGiven() string {
	select {
	case k := <-p.got:
		return k
	default:
		return ""
	}
}

// oneModel serves one model through the capturing adapter, with the given
// value as the provider's stored key.
type oneModel struct{ storedKey string }

func (m *oneModel) FindByModelName(context.Context, string, int64) ([]model.ProviderModel, error) {
	return []model.ProviderModel{{ID: 1, ModelName: "gm-secret-test", ProviderModel: "gm-secret-test", Weight: 1, Status: 1,
		Provider: model.Provider{Name: "key-capture", Status: 1, APIKey: m.storedKey}}}, nil
}

// secretResolverFor is the resolver a deployment wires when it runs in the
// given mode: its store under both reference schemes (phases.go does the
// same).
func secretResolverFor(t *testing.T, mode string) (*secret.SecretResolver, *secret.EncryptedDBStore) {
	t.Helper()
	key := make([]byte, 32)
	if mode == "gm" {
		key = key[:16] // SM4
	}
	cp, err := crypto.NewProvider(mode)
	require.NoError(t, err)
	store, err := secret.NewEncryptedDBStore(base64.StdEncoding.EncodeToString(key), cp)
	require.NoError(t, err)
	resolver := secret.NewSecretResolver(time.Minute)
	resolver.Register(store)
	resolver.Register(store.AsV2())
	return resolver, store
}

// gatewayChat posts one chat completion through the gateway chain the way
// app.go wires it (the setup mirrors gateway_guardrail_test.go) and returns
// the response and the key the adapter was given, or "" if it was not called.
func gatewayChat(t *testing.T, resolver *secret.SecretResolver, models router.ProviderModelRepo, adapter *keyCapturingProvider) (*httptest.ResponseRecorder, string) {
	t.Helper()
	registry := provider.NewRegistry()
	registry.Register(adapter.Name(), adapter)
	return gatewayChatThrough(t, resolver, models, registry, adapter)
}

// gatewayChatThrough is gatewayChat over a registry of the caller's making: an
// empty one is what a restart under another key leaves, startup having
// skipped the provider whose stored key it cannot open.
func gatewayChatThrough(t *testing.T, resolver *secret.SecretResolver, models router.ProviderModelRepo, registry *provider.Registry, adapter *keyCapturingProvider) (*httptest.ResponseRecorder, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.SystemSetting{}, &model.UsageLog{}))
	require.NoError(t, db.Exec("CREATE TABLE guardrail_rules (scope_mode TEXT DEFAULT 'all', api_key_ids TEXT, id INTEGER PRIMARY KEY, org_id INTEGER, name TEXT, type TEXT, direction TEXT, enabled BOOLEAN, config TEXT, severity TEXT, action TEXT, model_filter TEXT, version INTEGER, created_at DATETIME, updated_at DATETIME)").Error)
	require.NoError(t, db.Exec("CREATE TABLE provider_models (model_name TEXT, extra_config TEXT)").Error)

	orgID := int64(7)
	gs := guardrail.NewGuardrailService(db, nil)
	gs.RefreshSettings(t.Context())
	routes := router.NewResolver(registry, models, nil,
		map[router.StrategyName]router.RoutingStrategy{router.StrategyWeightedRandom: &router.WeightedRandomStrategy{}}, nil, nil, resolver, nil)
	svcs := &service.Services{UsageSvc: service.NewUsageService(repository.NewUsageLogRepo(db)), ActiveTracker: service.NewActiveRequestTracker(nil)}
	infra := &Infrastructure{Resolver: routes, Registry: registry,
		GatewaySvc: service.NewGatewayService(routes, registry, nil, nil, nil)}
	openai, _ := newGatewayProtocolHandlers(infra, svcs, gs)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("org_id", orgID) }, middleware.GuardrailsRequest(gs, nil))
	r.POST("/v1/chat/completions", openai.HandleChatCompletions)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gm-secret-test","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w, adapter.keyGiven()
}

func TestGatewayWiringUnderGMHandsTheAdapterTheStoredSecretInPlaintext(t *testing.T) {
	resolver, store := secretResolverFor(t, "gm")
	const plaintext = "sk-upstream-in-plaintext"
	stored, err := store.Encrypt(plaintext)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(stored, "enc2://"), "stored under SM4 as an enc2:// reference: %q", stored)

	adapter := &keyCapturingProvider{got: make(chan string, 4)}
	w, key := gatewayChat(t, resolver, &oneModel{storedKey: stored}, adapter)
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, plaintext, key)
}

// The same stored value in a deployment that has been switched back to
// standard mode without migrating its ciphertexts: the route is dropped, the
// adapter is not called, and no ciphertext travels upstream as a credential.
// The client gets the 503 that says it is a key problem, not a dead upstream.
func TestGatewayWiringDropsAProviderWhoseStoredSecretCannotBeOpened(t *testing.T) {
	_, gmStore := secretResolverFor(t, "gm")
	stored, err := gmStore.Encrypt("sk-upstream-in-plaintext")
	require.NoError(t, err)
	standard, _ := secretResolverFor(t, "standard")

	adapter := &keyCapturingProvider{got: make(chan string, 4)}
	w, key := gatewayChat(t, standard, &oneModel{storedKey: stored}, adapter)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "cannot be opened", "%s", w.Body.String())
	assert.Empty(t, key, "nothing reached the adapter")
}

// What that deployment really looks like after the restart: the provider is
// not in the registry at all, RegisterProvidersFromDB having skipped it. Its
// mappings drop out before the secret check, and the client was told the
// routes were circuit-open or disabled — to retry later, for as long as the
// key stays wrong.
func TestGatewayWiringNamesTheKeyWhenStartupSkippedTheProvider(t *testing.T) {
	_, gmStore := secretResolverFor(t, "gm")
	stored, err := gmStore.Encrypt("sk-upstream-in-plaintext")
	require.NoError(t, err)
	standard, _ := secretResolverFor(t, "standard")

	adapter := &keyCapturingProvider{got: make(chan string, 4)}
	w, key := gatewayChatThrough(t, standard, &oneModel{storedKey: stored}, provider.NewRegistry(), adapter)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "cannot be opened", "%s", w.Body.String())
	assert.NotContains(t, w.Body.String(), "retry later", "%s", w.Body.String())
	assert.Empty(t, key, "nothing reached the adapter")
}
