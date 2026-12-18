package app

import (
	"context"
	"log/slog"
	"time"

	"github.com/crosslink/internal/admin"
	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/secret"
	"github.com/crosslink/internal/service"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// Infrastructure holds the constructed infrastructure components:
// registry, health tracker, resolver, gateway service, retry budget, and registry sync.
type Infrastructure struct {
	Registry     *provider.Registry
	Health       *provider.HealthTracker
	Resolver     *router.Resolver
	GatewaySvc   *service.GatewayService
	RetryBudget  *provider.RetryBudget
	RegistrySync *provider.RegistrySync
	// CircuitSync shares the tracker's circuit state with the other
	// replicas (docs/design/stateless-scale-out.md §3); nil without Redis.
	CircuitSync *provider.CircuitSync
	Classifier  *service.ErrorClassifier
	// Plan-pool runtime state (docs/design/coding-token-plan-pool.md §7-8):
	// local quota windows, session → account bindings and shared cooldowns.
	// The resolver reads them to order a pool's accounts; the settlement path
	// records into them.
	AccountQuota     *router.AccountQuotaTracker
	AccountAffinity  *router.AccountAffinity
	AccountCooldowns *router.AccountCooldownStore
	// RuleEngine evaluates the routing rules (000141) on the resolver's
	// behalf; the traits middleware and the overlay's rule admin API (its
	// Simulate + Invalidate) reach it through here.
	RuleEngine *router.RuleEngine
}

// InfraDeps holds the dependencies needed to construct Infrastructure.
type InfraDeps struct {
	Config         *config.Config
	DB             *gorm.DB
	RDB            *redis.Client
	Repos          *repository.Repos
	Svcs           *service.Services
	SecretResolver *secret.SecretResolver
	Extensions     *Extensions
}

// ProvideInfrastructure constructs the infrastructure layer: provider registry,
// health tracker, retry budget, router resolver, and gateway service.
func ProvideInfrastructure(deps *InfraDeps) *Infrastructure {
	// Build strategy map (base + commercial extensions). Declared as vars so
	// the health-score closure can be injected after the HealthTracker exists.
	weightedStrategy := &router.WeightedRandomStrategy{}
	roundRobinStrategy := router.NewRoundRobinStrategy(deps.RDB)
	strategies := map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: weightedStrategy,
		router.StrategyRoundRobin:     roundRobinStrategy,
	}
	for name, s := range deps.Extensions.ExtraStrategies {
		strategies[name] = s
	}

	rc := admin.LoadResilienceConfig(deps.DB)

	registry := provider.NewRegistry()
	RegisterProvidersFromDB(deps.Config, deps.DB, registry, deps.SecretResolver)

	health := provider.NewHealthTrackerWithConfig(
		rc.CircuitBreakerThreshold,
		time.Duration(rc.CircuitBreakerDuration)*time.Second,
	)
	health.SetPersistentCooldown(time.Duration(rc.PersistentCooldown) * time.Second)
	health.SetRetryAfterBounds(time.Duration(rc.RetryAfterMin)*time.Second, time.Duration(rc.RetryAfterMax)*time.Second)

	retryBudget := provider.NewRetryBudget(deps.RDB, rc.RetryBudgetPerSecond)

	// Error classifier: TTL-cached rule table distinguishing persistent (quota/billing)
	// failures from transient ones. Loads once synchronously here; app.go runs the
	// background refresh loop bound to appCtx.
	classifier := service.NewErrorClassifier(service.AdaptErrorRuleLoader(deps.Repos.ErrorRuleRepo), 30*time.Second)

	resolver := router.NewResolver(
		registry, deps.Repos.ProviderModelRepo, health,
		strategies, deps.Svcs.LatencySvc, deps.Svcs.ActiveTracker, deps.SecretResolver,
		deps.Extensions.AliasResolver,
	)
	// r78 availability bound (config gateway.resolve_lookup_timeout): a
	// bounded miss reaches the existing degraded negative-cache / typed-503
	// path instead of holding the single-flight probe for the dial timeout.
	if d, err := time.ParseDuration(deps.Config.Gateway.ResolveLookupTimeout); err == nil && d > 0 {
		resolver.SetResolveTimeout(d)
	}
	// Pricing rules (time windows, tiers) are applied as routes leave the
	// resolver, so every consumer downstream quotes the same unit price.
	resolver.SetRoutePricer(deps.Svcs.PricingEngine)
	// Routing rules (000141) evaluate before the lookup for the same reason:
	// one rule may rewrite the target model and pin the request to a compute
	// zone, and every resolve of the request — fallbacks included — must see
	// the same pin.
	ruleEngine := router.NewRuleEngine(deps.Repos.RoutingRuleRepo)
	resolver.SetRuleEngine(ruleEngine)

	gatewaySvc := service.NewGatewayService(
		resolver, registry, deps.Svcs.LatencySvc, deps.Svcs.ActiveTracker, retryBudget,
	)

	// P4.5: wire the health-score closure into the resolver (cache-hit
	// demotion) and the two Community strategies (per-request Select, cache
	// hits included). The strategies get the resolver's 2s-cached view of the
	// score: their filterByHealth now runs on every request, and the raw
	// scorer would cost up to three Redis reads per primary per request. The
	// overlay's 4 strategies are wired separately in their main.go (B2). nil
	// rdb → skip (HealthScore would fail-open to 1.0 anyway, so wiring is
	// pointless).
	if deps.RDB != nil {
		resolver.SetHealthScoreFn(func(providerName, model string) float64 {
			return service.HealthScore(context.Background(), deps.RDB, health, providerName, model)
		})
		cachedHealthFn := resolver.CachedHealthScoreFn()
		weightedStrategy.SetHealthScoreFn(cachedHealthFn)
		roundRobinStrategy.SetHealthScoreFn(cachedHealthFn)
	}

	var registrySync *provider.RegistrySync
	if deps.RDB != nil {
		registrySync = provider.NewRegistrySync(deps.RDB, registry, deps.DB, deps.SecretResolver)
	}

	// Plan pool: a nil RDB keeps the stores in-process for good (they never
	// fail a request on Redis' behalf). The resolver reads them to order a
	// pool's accounts; the per-request engines and the settlement path reach
	// them through the service runtime.
	accountQuota := router.NewAccountQuotaTracker(deps.RDB)
	accountAffinity := router.NewAccountAffinity(deps.RDB)
	accountCooldowns := router.NewAccountCooldownStore(deps.RDB, deps.Repos.ProviderAccountRepo)
	resolver.SetAccountPool(deps.Repos.ProviderAccountRepo, accountQuota, accountCooldowns, accountAffinity)
	// Directed allocations (000140) ride on the same stores: read with the
	// pool, counted where the account's own windows are.
	allocUsage := router.NewAccountAllocationTracker(deps.RDB)
	resolver.SetAccountAllocations(deps.Repos.ProviderAccountAllocRepo, allocUsage)
	service.SetPlanPoolRuntime(&service.PlanPoolRuntime{
		Cooldowns: accountCooldowns, Quota: accountQuota, Affinity: accountAffinity,
		Touch:       deps.Repos.ProviderAccountRepo,
		Allocations: allocUsage, PrevKeyStamper: deps.Repos.ProviderCredentialRepo,
	})
	// Cooldowns that outlived a restart are replayed into the tracker. On a
	// database that has not run migration 000123 there is no accounts table
	// yet: nothing to replay, not an error.
	if err := router.RearmAccountCooldowns(context.Background(), health, deps.Repos.ProviderAccountRepo); err != nil {
		slog.Warn("plan pool: account cooldowns not replayed", "error", err)
	}

	// Circuit state across replicas (docs/design/stateless-scale-out.md §3).
	// The peer goes on after the replay above: replayed cooldowns are the
	// fleet's own records already, not news to publish. The fleet's open
	// circuits are loaded into the tracker by the app before it serves.
	var circuitSync *provider.CircuitSync
	if deps.RDB != nil {
		circuitSync = provider.NewCircuitSync(deps.RDB, health)
		health.SetPeer(circuitSync)
	}

	return &Infrastructure{
		Registry:         registry,
		Health:           health,
		Resolver:         resolver,
		GatewaySvc:       gatewaySvc,
		RetryBudget:      retryBudget,
		RegistrySync:     registrySync,
		CircuitSync:      circuitSync,
		Classifier:       classifier,
		AccountQuota:     accountQuota,
		AccountAffinity:  accountAffinity,
		AccountCooldowns: accountCooldowns,
		RuleEngine:       ruleEngine,
	}
}
