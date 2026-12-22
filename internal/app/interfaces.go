package app

import (
	"context"

	"github.com/crosslink/internal/admin"
	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/debug"
	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/handler"
	"github.com/crosslink/internal/mcp"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/secret"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/internal/settings"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// GateInterface abstracts license tier checking.
type GateInterface interface {
	RequirePro() error
	RequireEnterprise() error
	CurrentTier() string
}

// NoopGate is the Community default.
type NoopGate struct{}

func (NoopGate) RequirePro() error        { return nil }
func (NoopGate) RequireEnterprise() error { return nil }
func (NoopGate) CurrentTier() string      { return "community" }

// AppDeps holds shared services for Commercial Extensions to access.
// Set by Community during FullSetup, consumed by Commercial ExtraRoutes.
type AppDeps struct {
	DB             *gorm.DB
	Dialect        dialect.Dialect
	RDB            *redis.Client
	SecretResolver *secret.SecretResolver
	EncStore       *secret.EncryptedDBStore
	ActiveKeyPtr   *string
	Resolver       *router.Resolver
	CacheSvc       *service.CacheService
	Health         *provider.HealthTracker
	RetryBudget    *provider.RetryBudget
	// Classifier reads upstream errors as the route's fault or the request's;
	// the fallback engines of the overlay's own endpoints (images, audio,
	// embeddings, batch) inject it the way the Community handlers do.
	Classifier     *service.ErrorClassifier
	LatencySvc     *service.LatencyService
	UsageSvc       *service.UsageService
	BudgetSvc      *service.BudgetService // M5 ceiling reservation; consumed by overlay handlers (G-R3)
	BudgetAlertSvc service.BudgetAlertServiceInterface
	// PricingEngine applies the mappings' pricing rules on the route; exposed
	// so the overlay's rule admin API can drop its cache after a write.
	PricingEngine *service.PricingEngine
	// RuleEngine evaluates the routing rules (000141); the overlay's admin
	// handler needs it for the online simulate and the post-write invalidation.
	RuleEngine     *router.RuleEngine
	GuardrailSvc   *guardrail.GuardrailService
	Config         *config.Config
	Settings       *settings.Provider // runtime DB-backed operational config (P2)
	PermCache      *middleware.PermissionCache
	KeySvc         *service.KeyService
	DebugStore     *debug.Store
	Crypto         crypto.CryptoProvider
	OrgCache       *middleware.OrgCache
	TeamCache      *middleware.TeamCache    // budget / rate-limit / attribution metadata of teams
	ProjectCache   *middleware.ProjectCache // budget and token quota of projects
	AuditSvc       *service.AuditService    // set by commercial ExtraPublicRoutes; nil in Community
	VideoTaskSvc   *service.VideoTaskService
	DataLensStore  repository.MetricsStore
	DataLensRepo   *repository.DataLensRepository
	DataLensAggSvc *service.DataLensAggregatorService // manual aggregate refresh seam (POST /datalens/refresh-aggregates); always constructed, only Run() is dialect-gated
	AppCtx         context.Context                    // application-lifetime context for background goroutines
	// AdminHandlers are the community admin handlers, set during FullSetup
	// before ExtraRoutes runs. The overlay's key rotation (000140) rides on
	// the provider handler's key storage and after-change hooks.
	AdminHandlers *admin.AdminHandlers
	// ResponsesHandler serves /v1/responses. Set during FullSetup before
	// ExtraGatewayRoutes runs, so the overlay can attach what only its edition
	// has (guard-cap alerting).
	ResponsesHandler *handler.ResponsesHandler
	// SetGuardExceed hands one cap-exceedance hook to every gateway endpoint
	// that keeps per-(provider, model) dispatch caps — chat, messages,
	// responses and video — so none is left out by omission (chat and messages
	// used to be). Set by FullSetup before ExtraGatewayRoutes runs; the
	// overlay's own endpoints install their hook on their own handlers.
	SetGuardExceed func(fn service.GuardExceedHook)
}

// guardExceedTarget is a handler or service whose dispatch caps report
// their exceedances through service.GuardExceedHook.
type guardExceedTarget interface {
	SetGuardExceed(fn service.GuardExceedHook)
}

// guardExceedInstaller returns the AppDeps.SetGuardExceed for these targets:
// one call hands the hook to all of them.
func guardExceedInstaller(targets ...guardExceedTarget) func(fn service.GuardExceedHook) {
	return func(fn service.GuardExceedHook) {
		for _, t := range targets {
			t.SetGuardExceed(fn)
		}
	}
}

// Extensions holds Commercial-only plugins injected at startup.
type Extensions struct {
	ExtraProviders  []func(*config.Config, *gorm.DB)
	ExtraStrategies map[router.StrategyName]router.RoutingStrategy
	// GuardrailConfigTransform: adaptive-tuning seam (plan 2026-11-20 v1.7
	// D1/D2). Applied per engine build in GuardrailService.getEngine; nil in
	// Community (identity — zero behavior change, zero DB reads).
	GuardrailConfigTransform guardrail.ConfigTransformFunc
	AliasResolver            router.AliasResolver
	ExtraMiddlewares         []func(*gin.RouterGroup, *Extensions)
	ExtraRoutes              func(*gin.RouterGroup, *Extensions)
	ExtraMCPRoutes           func(*gin.RouterGroup, *Extensions)     // mcpGroup (independent route group)
	ExtraGatewayRoutes       func(*gin.RouterGroup, *Extensions)     // gwGroup — inject multimodal/new-protocol public endpoints (e.g. /v1/images, /v1/audio, /v1/embeddings, /v1/batch)
	ExtraPublicRoutes        func(*gin.Engine, *Extensions)          // public routes (no auth, e.g. SSO login)
	ExtraEngineRoutes        func(*gin.Engine, *Extensions)          // main router (for docs, etc.)
	MCPEncSetter             func(encStore *secret.EncryptedDBStore) // called by app.go after encStore is ready
	MCPSettingsSetter        func(p mcp.MCPSettingsProvider)         // called by app.go after the settings provider is ready
	ExtraSecretStores        func(resolver *secret.SecretResolver)   // registers the external key managers after the built-in stores; nil in Community
	IPPolicy                 service.IPPolicy
	KeyWindowPolicy          service.KeyWindowPolicy  // pro seam: API-key time-window admission (design: api-key-time-window-control); Noop in Community
	AssemblerHook            middleware.AssemblerHook // enterprise seam: per-Key template permission check; nil in Community
	ToolObserver             domain.ToolObserver      // pro seam: agent toolset profiling collector; nil in Community
	Gate                     GateInterface
	Deps                     *AppDeps
}

func NoopExtensions() *Extensions {
	return &Extensions{
		Gate:            NoopGate{},
		ExtraStrategies: map[router.StrategyName]router.RoutingStrategy{},
		IPPolicy:        service.NoopPolicy{},
		KeyWindowPolicy: service.NoopWindowPolicy{},
	}
}
