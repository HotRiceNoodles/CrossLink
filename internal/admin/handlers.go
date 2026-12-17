package admin

import (
	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/debug"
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

// AdminHandlers holds all admin handler instances.
type AdminHandlers struct {
	Provider      *ProviderHandler
	Model         *ModelHandler
	ModelCatalog  *ModelCatalogHandler
	Key           *KeyHandler
	Usage         *UsageHandler
	System        *SystemHandler
	Debug         *DebugHandler
	License       *LicenseHandler
	Preferences   *PreferencesHandler
	ErrorRule     *ErrorRuleHandler
	Routing       *RoutingHandler
	Onboarding    *OnboardingHandler
	Templates     *TemplateHandler
	Readiness     *ReadinessHandler
	Setup         *SetupHandler
	SsrfAllowlist *SsrfAllowlistHandler
	Perms         gin.HandlerFunc
}

// AdminDeps groups the dependencies required to construct admin handlers.
type AdminDeps struct {
	DB               *gorm.DB
	RDB              *redis.Client
	Repos            *repository.Repos
	Svcs             *service.Services
	Resolver         *router.Resolver
	Registry         *provider.Registry
	Health           *provider.HealthTracker
	RetryBudget      *provider.RetryBudget
	CacheSvc         *service.CacheService
	SecretResolver   *secret.SecretResolver
	EncStore         *secret.EncryptedDBStore
	DebugStore       *debug.Store
	Crypto           crypto.CryptoProvider
	Config           *config.Config
	Settings         *settings.Provider    // runtime DB-backed operational config
	AuditSvc         *service.AuditService // set by commercial build; nil in Community
	TemplateRegistry *service.TemplateRegistry
	TemplateSync     *service.TemplateRegistrySync // nil when Redis absent
	// SsrfAllowlist is the shared hot-reload service (B5); created by the app
	// before handlers so the same instance performs the cold-start load.
	SsrfAllowlist *service.SsrfAllowlistService
}

// ProvideAdminHandlers constructs all admin handlers from their dependencies.
func ProvideAdminHandlers(deps *AdminDeps) *AdminHandlers {
	readiness := NewReadinessChecker(deps.DB, deps.Config)
	readiness.SetSettingsProvider(deps.Settings)
	// Shared re-auth manager for sensitive admin operations (B5): tokens
	// minted on the reauth endpoint are verified on write endpoints. With
	// Redis configured the state (tokens + rate limits) is SHARED across
	// replicas with atomic consume; otherwise node-local (Mode()=="local").
	adminReauth := NewReauthManager(deps.RDB)
	h := &AdminHandlers{
		Provider: NewProviderHandler(
			deps.Repos.ProviderRepo,
			deps.Repos.ProviderModelCRUDRepo,
			deps.Resolver,
			deps.Registry,
			deps.CacheSvc,
			deps.SecretResolver,
			deps.EncStore,
			deps.AuditSvc,
			deps.Svcs.UsageSvc,
			deps.Svcs.LatencySvc,
		),
		Model: NewModelHandler(
			deps.Repos.ProviderModelCRUDRepo,
			deps.Resolver,
			deps.CacheSvc,
			deps.AuditSvc,
		),
		ModelCatalog: NewModelCatalogHandler(deps.Repos.ModelCatalogRepo, deps.AuditSvc),
		Key: NewKeyHandler(
			deps.Svcs.KeySvc,
			deps.Repos.TeamRepo,
			deps.RDB,
			deps.AuditSvc,
		).WithUserRepo(deps.Repos.UserRepo),
		Usage: NewUsageHandler(deps.DB, "", deps.AuditSvc),
		System: NewSystemHandler(
			deps.DB,
			deps.RDB,
			deps.Config.Admin,
			deps.Svcs.UsageSvc,
			deps.DebugStore,
			deps.Health,
			deps.RetryBudget,
			deps.AuditSvc,
		),
		Debug: NewDebugHandler(
			deps.DebugStore,
			deps.AuditSvc,
			deps.Svcs.KeySvc,
			deps.Config.Server.Port,
			deps.DB,
		),
		License:     NewLicenseHandler(deps.DB, deps.Config),
		Preferences: NewPreferencesHandler(deps.Repos.UserRepo, deps.AuditSvc),
		ErrorRule:   NewErrorRuleHandler(deps.Repos.ErrorRuleRepo, deps.AuditSvc),
		Routing:     NewRoutingHandler(deps.DB, deps.Repos.ProviderModelRepo),
		Onboarding: func() *OnboardingHandler {
			h := NewOnboardingHandler(
				deps.DB,
				deps.EncStore,
				deps.Crypto,
				deps.SecretResolver,
				deps.Registry,
				deps.Resolver,
				deps.CacheSvc,
				deps.AuditSvc,
			)
			h.SetSettingsProvider(deps.Settings)
			return h
		}(),
		Templates:     NewTemplateHandler(deps.DB, deps.TemplateRegistry, deps.TemplateSync, deps.CacheSvc, deps.AuditSvc),
		Readiness:     NewReadinessHandler(readiness),
		Setup:         NewSetupHandler(deps.DB, deps.AuditSvc),
		SsrfAllowlist: NewSsrfAllowlistHandler(deps.SsrfAllowlist, adminReauth, deps.Repos.UserRepo, deps.AuditSvc),
		Perms:         GetPermissionsHandlerWith(deps.Repos.RoleRepo, readiness, deps.Repos.TeamRepo, deps.Repos.OrgRepo),
	}
	// Runtime settings provider (may be nil in handler-level tests). Wired
	// via setter to keep NewSystemHandler's signature stable for the
	// commercial overlay's construction path.
	h.System.SetSettingsProvider(deps.Settings)
	// Full config for the install summary (master key / currency / crypto
	// mode live outside AdminConfig). Same additive setter pattern.
	h.System.SetFullConfig(deps.Config)
	// Plan-pool batch model sync (provider_batch_sync.go); additive setter for
	// the same reason — NewProviderHandler's signature stays as it is.
	h.Provider.SetModelCRUD(deps.Repos.ProviderModelCRUDRepo)
	return h
}
