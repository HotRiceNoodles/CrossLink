package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	// Registers /debug/pprof/* handlers on http.DefaultServeMux; exposed ONLY
	// behind CL_PPROF=1 + gateway auth (see the gated route below).
	_ "net/http/pprof"
	"os"
	"os/signal"
	"syscall"
	"time"

	"bufio"
	"net"
	"strings"

	"github.com/crosslink/internal/admin"
	"github.com/crosslink/internal/apidoc"
	"github.com/crosslink/internal/behavior"
	"github.com/crosslink/internal/billingintegrity"
	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/debug"
	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/handler"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/secret"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/internal/settings"
	"github.com/crosslink/internal/unknownparams"
	"github.com/crosslink/internal/version"
	"github.com/crosslink/internal/worker"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

func FullSetup(cfg *config.Config, db *gorm.DB, rdb *redis.Client, ext *Extensions, dia dialect.Dialect) {
	// Rig/ops forensics switch (CL_LOG_LEVEL=debug): lowers the default
	// slog logger to Debug so settlement/probe traces are emitted. Default
	// (unset/any other value) keeps Info — zero production noise.
	if os.Getenv("CL_LOG_LEVEL") == "debug" {
		slog.SetLogLoggerLevel(slog.LevelDebug)
	}
	if ext == nil {
		ext = NoopExtensions()
	}

	buildAuth(db, cfg)

	// H1: warn loudly when the static config auth key is set. This key bypasses
	// all per-API-key enforcement (budget, model/route allow-lists, rate limits)
	// and has no expiry or disable mechanism — if leaked it is full, untraceable
	// access. Prefer database-managed API keys; if used, treat as a root credential.
	if cfg.Gateway.AuthKey != "" {
		slog.Warn("gateway.auth_key is set — this static key bypasses all per-key limits and cannot be expired/disabled; use only as a root credential and rotate via config restart if compromised")
	}

	// SSRF internal allowlist (B5: hot-reloadable via the admin page).
	// Effective policy precedence: page/DB override > env
	// CL_GATEWAY_INTERNAL_ALLOW_CIDRS > YAML gateway.internal_allow_cidrs >
	// strict default. Cold start is fail-closed: a DB read failure or an
	// invalid stored row publishes the STRICT policy (never the possibly
	// wider env/YAML value) and the fault is surfaced via the status API.
	// The service is created before anything dials so no outbound request
	// can race the initial publish; the refresh/broadcast loop starts once
	// the app context exists (see below).
	ssrfAllowlistSvc := service.NewSsrfAllowlistService(db, rdb, cfg.Gateway.InternalAllowCIDRs, cfg.Gateway.InternalAllowCIDRsFromEnv)
	ssrfAllowlistSvc.LoadColdStart(context.Background())

	// Crypto provider (standard or GM mode)
	cryptoProvider, err := crypto.NewProvider(cfg.Crypto.Mode)
	if err != nil {
		slog.Error("failed to create crypto provider", "error", err)
		os.Exit(1)
	}
	slog.Info("crypto provider initialized", "mode", cfg.Crypto.Mode)

	if err := config.SeedProviders(db, "configs/providers.yaml"); err != nil {
		slog.Warn("failed to seed providers", "error", err)
	}
	if err := config.SeedPromptTemplates(db, "configs/prompt_templates.yaml"); err != nil {
		slog.Warn("failed to seed prompt templates", "error", err)
	}

	// Optional zero-cost demo mode: seed a mock provider + demo key. An empty
	// demo.api_key is auto-generated (persisted in system_settings, logged at
	// INFO — it is a mock-only public credential). Disabled by default;
	// errors are non-fatal (logged) — a refused seed never blocks startup.
	if cfg.Demo.Enabled {
		demoKey := cfg.Demo.APIKey
		if strings.TrimSpace(demoKey) == "" {
			demoKey = service.ResolveDemoKey(db)
		}
		if err := service.EnsureDemoSeed(db, demoKey, cryptoProvider); err != nil {
			slog.Warn("demo seed skipped", "error", err)
		} else {
			slog.Info("demo mode seeded", "provider", "mock-demo")
		}
	}

	// Secrets
	secrets := buildSecrets(db, cfg, ext, cryptoProvider, rdb)
	defer secrets.CleanupCancel()

	// Runtime operational config: system_settings row > yaml/env baseline.
	// Constructed after buildSecrets (needs the enc store for smtp_password)
	// and before route registration (middleware closures capture it).
	settingsProvider := settings.NewProvider(db, cfg, secrets.EncStore)
	// The MCP service is constructed in main (before FullSetup) — hand it the
	// provider via the extension hook (same pattern as MCPEncSetter).
	if ext.MCPSettingsSetter != nil {
		ext.MCPSettingsSetter(settingsProvider)
	}

	// Config doctor startup summary: log danger/warn check ids so CLI/docker
	// users get the same signal as the dashboard panel. Read-only, never fatal.
	admin.LogReadinessSummary(db, cfg)

	// Repositories
	repos := repository.ProvideRepos(db)

	// Permission cache for RBAC
	permCache := middleware.NewPermissionCache(repos.RoleRepo)
	if err := permCache.Load(); err != nil {
		slog.Warn("failed to load permission cache", "error", err)
	}

	// Pin the statistics timezone so day buckets and query windows agree with
	// the DB session timezone set in main. The setup-wizard DB row
	// (stats_timezone) wins over database.timezone — same precedence main.go
	// applies when building the DSN.
	statsTZ := admin.LoadStatsTimezone(db)
	if statsTZ == "" {
		statsTZ = cfg.Database.Timezone
	}
	admin.SetStatsTimezone(statsTZ)

	// Services
	cacheRdb := InitCacheRedis(cfg.Cache.Redis)
	svcs := service.ProvideServices(repos, rdb, cacheRdb, db, &cfg.Cache, cryptoProvider, cfg.DataLens, dia, cfg.Gateway.BudgetMarkerTTL, cfg.Gateway.BudgetReapInterval)
	guardrailSvc := guardrail.NewGuardrailService(db, rdb)
	// Adaptive-tuning seam (commercial-only; nil in Community = identity).
	if ext != nil && ext.GuardrailConfigTransform != nil {
		guardrailSvc.SetConfigTransform(ext.GuardrailConfigTransform)
	}

	guardrailSvc.SetReviewSecrets(secrets.SecretResolver, secrets.EncStore)

	// Seed the default credential_detection baseline rule (zero-config safety
	// floor). Idempotent; non-fatal — guardrails are non-critical, a seed error
	// must not block startup.
	if err := guardrail.SeedDefaultRules(db); err != nil {
		slog.Warn("failed to seed default guardrail rules", "error", err)
	} else {
		slog.Info("guardrail default rules seeded")
	}

	// Load middleware log config from DB
	var mlCfg model.SystemSetting
	if db.Where("system_settings.key = ?", "log_middleware_errors").First(&mlCfg).Error == nil {
		var cfg service.MiddlewareLogConfig
		if json.Unmarshal([]byte(mlCfg.Value), &cfg) == nil {
			svcs.UsageSvc.SetMiddlewareLogConfig(&cfg)
		}
	}
	guardrailSvc.RefreshSettings(context.Background())

	// Background task context (for graceful shutdown)
	appCtx, appCancel := context.WithCancel(context.Background())
	teamCache := middleware.NewTeamCache(repos.TeamRepo, appCtx)
	orgCache := middleware.NewOrgCache(repos.OrgRepo, appCtx)
	projectCache := middleware.NewProjectCache(repos.ProjectRepo, appCtx)
	// Fail-safe budget metadata (r61 53-request class): keep enforcing on a
	// last-known-good snapshot while the DB is down; cold cache = reject.
	if d, err := time.ParseDuration(cfg.Gateway.BudgetMetadataStaleWindow); err == nil && d > 0 {
		teamCache.SetStaleWindow(d)
		orgCache.SetStaleWindow(d)
		projectCache.SetStaleWindow(d)
	}
	if d, err := time.ParseDuration(cfg.Gateway.BudgetMetadataTTL); err == nil && d > 0 {
		teamCache.SetTTL(d)
		orgCache.SetTTL(d)
		projectCache.SetTTL(d)
	}
	// r78 availability bound: cache-miss lookups against an unreachable DB
	// release the admission slot in bounded time and fall through to the
	// SAME LKG/fail-closed chain (no admission or billing change).
	if d, err := time.ParseDuration(cfg.Gateway.BudgetMetadataLookupTimeout); err == nil && d > 0 {
		teamCache.SetLookupTimeout(d)
		orgCache.SetLookupTimeout(d)
		projectCache.SetLookupTimeout(d)
	}
	// A lost project token-quota counter is rebuilt from the usage ledger.
	svcs.BudgetSvc.SetTokenUsageSource(repos.UsageLogRepo.SumProjectTokens)
	// Same for the pricing volume-tier counters.
	svcs.PricingEngine.SetVolumeUsageSource(repos.PricingRuleRepo.SumMappingTokens)
	// r78e follow-up: the two remaining UNBOUNDED request-path DB lookups —
	// auth cold-key hash lookup (+ last_used_at write) in KeyService, and the
	// semantic-cache middleware's provider_models config lookup, which runs
	// before the bounded resolver. Same bound pattern as above: latency-only,
	// typed fail-closed unchanged (ErrAuthUnavailable 503 / default cache
	// policy + resolver rejection), no admission or billing widening.
	if d, err := time.ParseDuration(cfg.Gateway.AuthLookupTimeout); err == nil && d > 0 {
		svcs.KeySvc.SetAuthLookupTimeout(d)
	}
	if d, err := time.ParseDuration(cfg.Gateway.ModelConfigLookupTimeout); err == nil && d > 0 {
		svcs.CacheSvc.SetModelConfigLookupTimeout(d)
	}
	// D-R1 crash floor (r78c 8-ID class): every F1' settle intent is
	// journaled to local disk BEFORE its first attempt; the boot replay
	// below is SYNCHRONOUS (billable admission on THIS instance starts on
	// post-replay counters) and runs under the calibration lock so no
	// replica's raise can interleave. Residual windows (surviving replicas
	// until their next raise; kill->reboot gap; power loss) are documented
	// in docs/deployment/problem-report-2026-10-22-settle-recovery-bootbound.md.
	// STRICT boot recovery gate (v2 review): an unopenable journal is a
	// billing-integrity failure -> refuse to start; the locked replay must
	// COMPLETE before this assembly returns (serving starts only after),
	// retrying while the lock store/lock is unavailable.
	jdir := filepath.Join(filepath.Dir(cfg.Usage.SpoolDir), "settle-journal")
	if jerr := svcs.BudgetSvc.OpenSettleJournal(jdir); jerr != nil {
		slog.Error("settle journal NOT openable — refusing to start (billing-integrity component)",
			"dir", jdir, "error", jerr)
		os.Exit(1)
	}
	// v5: the calibration's near/far boundary must match the JOURNAL's
	// settle-once guard (same markerTTL) — injected from the same config.
	if mt, terr := time.ParseDuration(cfg.Gateway.BudgetMarkerTTL); terr == nil && mt > 0 {
		svcs.BudgetCalSvc.SetJournalGuard(mt + 10*time.Minute + time.Hour)
	}
	svcs.BudgetCalSvc.SetLiveIntentCheck(svcs.BudgetSvc.JournalLiveIntents)
	if gerr := svcs.BudgetSvc.SettleJournalBootGate(appCtx, svcs.BudgetCalSvc); gerr != nil {
		slog.Error("settle journal boot gate aborted (context canceled)", "error", gerr)
	}
	// P-1 fix (r78l forensics): a request in flight at the kill left its
	// reserve estimate inside budget with an expired mark; nothing ran the
	// reaper until the first hourly calibration, so counters sat above the
	// ledger for the whole boot window. Reap once immediately after the
	// gate — idempotent, bounded, releases only marks past their TTL.
	if n := svcs.BudgetSvc.ReapExpiredReservations(appCtx, time.Now()); n > 0 {
		slog.Warn("boot reaper released expired reservations", "count", n)
	}
	// Marks still INSIDE their TTL at boot (an in-flight request at the
	// kill, reserved seconds before death) release only after expiry: one
	// delayed reap covers the boot window; the maintenance rounds reap on
	// every tick afterwards.
	if mt, terr := time.ParseDuration(cfg.Gateway.BudgetMarkerTTL); terr == nil && mt > 0 {
		time.AfterFunc(mt+30*time.Second, func() {
			if n := svcs.BudgetSvc.ReapExpiredReservations(appCtx, time.Now()); n > 0 {
				slog.Warn("post-boot delayed reaper released expired reservations", "count", n)
			}
		})
	}
	go svcs.BudgetSvc.SettleJournalMaintenance(appCtx, svcs.BudgetCalSvc)
	// Background refresh: keep permission cache in sync across instances
	permCache.RunRefreshLoop(appCtx, 60*time.Second)

	// Load log_content setting into cache
	var logContentSetting model.SystemSetting
	if err := db.Where("system_settings.key = ?", "log_content").First(&logContentSetting).Error; err == nil {
		svcs.UsageSvc.SetContentLogEnabled(logContentSetting.Value == "true")
	}

	// Debug store（容量/体积上限为部署参数；采样策略三键持久化于 system_settings，启动读回）
	debugStore := debug.NewStore(100, 10*1024*1024)
	var debugModeSetting model.SystemSetting
	if err := db.Where("system_settings.key = ?", "debug_mode").First(&debugModeSetting).Error; err == nil {
		debugStore.SetEnabled(debugModeSetting.Value == "true")
	}
	if v := readSystemSetting(db, "debug_sampling_rate"); v != "" {
		if r, err := strconv.Atoi(v); err == nil {
			debugStore.SetSamplingRate(r)
		}
	} else {
		debugStore.SetSamplingRate(100) // 缺省全量：开启后即有记录；0 是显式「不记录」策略
	}
	if v := readSystemSetting(db, "debug_only_failed"); v != "" {
		debugStore.SetOnlyFailed(v == "true")
	}

	// Wire guardrail engine callbacks
	guardrailSvc.SetIsDebugEnabled(debugStore.IsEnabled)
	guardrailSvc.SetRedisClient(rdb)
	// Cross-instance rules/settings reload: subscribe for the process
	// lifetime. Convergence on other instances is TTL-bounded best-effort,
	// not atomic; staleness is observable via
	// cl_guardrail_rules_last_loaded_success_timestamp_seconds.
	guardrailSvc.StartReloadSubscription(context.Background())
	if ext.Gate != nil {
		guardrailSvc.SetCheckLicenseTier(ext.Gate.CurrentTier)
	}

	// Cache service configuration
	var cacheEnabled model.SystemSetting
	if err := db.Where("system_settings.key = ?", "cache_enabled").First(&cacheEnabled).Error; err == nil {
		svcs.CacheSvc.SetEnabled(cacheEnabled.Value == "true")
	}
	var cacheDefaultTTL model.SystemSetting
	if err := db.Where("system_settings.key = ?", "cache_default_ttl").First(&cacheDefaultTTL).Error; err == nil {
		if d, err := time.ParseDuration(cacheDefaultTTL.Value); err == nil {
			svcs.CacheSvc.SetDefaultTTL(d)
		}
	}
	var cacheEmbeddingsTTL model.SystemSetting
	if err := db.Where("system_settings.key = ?", "cache_embeddings_ttl").First(&cacheEmbeddingsTTL).Error; err == nil {
		if d, err := time.ParseDuration(cacheEmbeddingsTTL.Value); err == nil {
			svcs.CacheSvc.SetEmbeddingsTTL(d)
		}
	}

	// Infrastructure layer
	// MUST run before ProvideInfrastructure: boot-registered providers build
	// their stream transports here, and transports snapshot the per-host
	// connection cap at creation time. Calling it later (as this used to)
	// silently left every boot provider on the default cap — the configured
	// gateway.upstream_max_conns_per_host only ever applied to providers
	// created later via admin CRUD (found via the 1500-stream capacity run:
	// upstream peak pinned at 200 despite an env override).
	provider.SetMaxConnsPerHost(cfg.Gateway.UpstreamMaxConnsPerHost)
	// Idle-pool sizing is a deployment property (default 20/host, 400 total
	// churned ~111 conns/s at 1200 concurrent streams and saturated the
	// Windows ephemeral range in ~100s — r12c/r13). Raise toward the steady
	// concurrent-stream count so released conns are reused, not redialed.
	provider.SetMaxIdleConns(cfg.Gateway.UpstreamMaxIdleConnsPerHost, cfg.Gateway.UpstreamMaxIdleConns)
	// An upstream proxy is opted into (gateway.upstream_proxy) and taken by the
	// transports as they are built — here, before the first provider is.
	if err := provider.SetUpstreamProxy(cfg.Gateway.UpstreamProxy); err != nil {
		slog.Warn("gateway.upstream_proxy ignored; upstream requests go direct", "error", err)
	}
	infra := ProvideInfrastructure(&InfraDeps{
		Config:         cfg,
		DB:             db,
		RDB:            rdb,
		Repos:          repos,
		Svcs:           svcs,
		SecretResolver: secrets.SecretResolver,
		Extensions:     ext,
	})

	// Background refresh: keep resilience cooldowns/thresholds in sync without restart
	go admin.RunResilienceRefreshLoop(appCtx, db, infra.Health, 30*time.Second)
	// Background refresh: keep the runtime settings snapshot in sync across
	// instances (admin writes hot-apply locally via RefreshNow).
	go settingsProvider.RunRefreshLoop(appCtx, 30*time.Second)
	// SSRF allowlist (B5): bounded-TTL pull plus Redis invalidation broadcast
	// keeps every instance's policy converging after a page change.
	go ssrfAllowlistSvc.Start(appCtx)
	// Background refresh: keep the error-classification rule table hot-reloaded
	go infra.Classifier.RunRefreshLoop(appCtx)

	// Circuit prober: while any circuit is open, probe the upstream with a
	// 1-token chat every interval and close it as soon as recovery is
	// verified. Enabled by default; the interval/enabled settings take effect
	// on restart.
	if rcProbe := admin.LoadResilienceConfig(db); rcProbe.CircuitProbeEnabled != 0 {
		prober := service.NewCircuitProber(
			infra.Health, infra.Registry,
			repos.ProviderRepo, repos.ProviderModelCRUDRepo,
			secrets.SecretResolver,
			time.Duration(rcProbe.CircuitProbeInterval)*time.Second,
		)
		go prober.Run(appCtx)
	}

	// Health prober (000141, docs/design/routing-rules-and-channel-strategies.md
	// §5): the slow-cycle counterpart that probes the channels still HEALTHY,
	// so a failing one leaves rotation before real traffic finds out. Off by
	// default — a probe is real upstream spend. Unlike the circuit prober the
	// switch and the interval are re-read while running: an opt-in feature
	// must also switch off from the console, or the spend continues until a
	// restart. Results reach GET /admin/api/providers/health.
	var healthProbeStore service.ProbeStore
	if rdb != nil {
		healthProbeStore = service.NewRedisProbeStore(rdb, time.Duration(admin.LoadResilienceConfig(db).HealthProbeInterval)*time.Second)
	} else {
		healthProbeStore = service.NewMemoryProbeStore()
	}
	healthProber := service.NewHealthProber(
		infra.Health, infra.Registry,
		repos.ProviderModelCRUDRepo,
		secrets.SecretResolver,
		0, // the interval comes from the settings below
		healthProbeStore,
	)
	go healthProber.Run(appCtx, func() (bool, time.Duration) {
		rc := admin.LoadResilienceConfig(db)
		return rc.HealthProbeEnabled != 0, time.Duration(rc.HealthProbeInterval) * time.Second
	})

	// Handlers

	// A DataLens query no pre-aggregation level covers is aggregated from
	// usage_logs, with the hourly aggregation's own SELECT.
	dataLensStore := repository.NewPgMetricsStore(db, dia)
	dataLensStore.SetOnTheFlySource(svcs.DataLensAggSvc.OnTheFly)

	// Populate extension deps for Commercial
	ext.Deps = &AppDeps{
		DB:             db,
		Dialect:        dia,
		RDB:            rdb,
		SecretResolver: secrets.SecretResolver,
		EncStore:       secrets.EncStore,
		ActiveKeyPtr:   secrets.ActiveKeyPtr,
		CacheSvc:       svcs.CacheSvc,
		UsageSvc:       svcs.UsageSvc,
		BudgetSvc:      svcs.BudgetSvc,
		BudgetAlertSvc: svcs.BudgetAlertSvc,
		PricingEngine:  svcs.PricingEngine,
		RuleEngine:     infra.RuleEngine,
		Resolver:       infra.Resolver,
		Health:         infra.Health,
		RetryBudget:    infra.RetryBudget,
		Classifier:     infra.Classifier,
		LatencySvc:     svcs.LatencySvc,
		GuardrailSvc:   guardrailSvc,
		Config:         cfg,
		Settings:       settingsProvider,
		PermCache:      permCache,
		KeySvc:         svcs.KeySvc,
		DebugStore:     debugStore,
		Crypto:         cryptoProvider,
		OrgCache:       orgCache,
		TeamCache:      teamCache,
		ProjectCache:   projectCache,
		DataLensStore:  dataLensStore,
		DataLensRepo:   repos.DataLensRepo,
		DataLensAggSvc: svcs.DataLensAggSvc,
		AppCtx:         appCtx,
	}
	openaiHandler, anthropicHandler := newGatewayProtocolHandlers(infra, svcs, guardrailSvc)
	responsesHandler := newGatewayResponsesHandler(infra, svcs, guardrailSvc, rdb, ext)
	ext.Deps.ResponsesHandler = responsesHandler // the overlay attaches what only its edition has
	usageQueryHandler := handler.NewUsageQueryHandler(svcs.BudgetSvc)
	portalUsageHandler := handler.NewPortalUsageHandler(svcs.BudgetSvc)
	templateCatalogHandler := handler.NewTemplateCatalogHandler(db)

	// Video gateway
	videoTaskSvc := service.NewVideoTaskService(rdb, secrets.EncStore, infra.Registry, svcs.UsageSvc)
	videoTaskSvc.SetBudgetSvc(svcs.BudgetSvc) // completion-time budget reporting
	// Billing rows that settle with no request around — a video task's
	// completion, an executed batch file — take the request handlers' durable
	// path (write-ahead log, bounded workers, emergency spool) to the ledger,
	// instead of one database write whose failure cost the row for good.
	svcs.UsageSvc.SetDurableSink(func(entry *service.UsageEntry) {
		handler.SubmitUsageEntry(svcs.UsageSvc, entry)
	})
	// Bill video tasks whether or not anyone polls their status (audit #13).
	videoTaskSvc.StartSettlement(appCtx)
	ext.Deps.VideoTaskSvc = videoTaskSvc // expose to commercial overlay
	videoHandler := handler.NewVideoHandler(
		videoTaskSvc, infra.Resolver, infra.Health,
		svcs.UsageSvc, svcs.ActiveTracker, svcs.IdemCache, infra.RetryBudget,
	)

	// Inject the error classifier into every fallback-engine consumer (NB1 chain).
	infra.GatewaySvc.SetClassifier(infra.Classifier)
	infra.GatewaySvc.SetGuardRDB(rdb)
	openaiHandler.SetClassifier(infra.Classifier)
	openaiHandler.SetGuardRDB(rdb)
	openaiHandler.SetBudgetSvc(svcs.BudgetSvc)
	anthropicHandler.SetBudgetSvc(svcs.BudgetSvc)
	videoHandler.SetClassifier(infra.Classifier)
	videoHandler.SetGuardRDB(rdb)
	// One hook, every endpoint that keeps the caps: the overlay hands it over
	// once (AppDeps.SetGuardExceed) instead of reaching into each handler.
	ext.Deps.SetGuardExceed = guardExceedInstaller(infra.GatewaySvc, openaiHandler, videoHandler, responsesHandler)

	// Census of unmodeled request fields and beta tokens (gateway adaptation
	// plan §8): fed by the UnknownParams gateway middleware, read by the
	// settings card. nil redis = disabled.
	unknownParamRec := unknownparams.NewRecorder(rdb)

	// Token-estimation calibration (context analysis); nil redis -> memory-only
	calibSvc := service.NewCalibrationService(rdb)
	anthropicHandler.SetCalibration(calibSvc)
	openaiHandler.SetCalibration(calibSvc)
	responsesHandler.SetCalibration(calibSvc)

	// Agent toolset profiling (Pro overlay seam); nil in Community — the
	// handlers then skip observation entirely on the hot path.
	anthropicHandler.SetToolObserver(ext.ToolObserver)
	openaiHandler.SetToolObserver(ext.ToolObserver)

	usageWorkers := worker.NewPool("usage", cfg.Usage.Workers, cfg.Usage.QueueSize, cfg.Usage.OverflowCap)
	handler.SetUsageWorkers(usageWorkers)
	// Disk spill for billing rows the pool cannot accept (queue + overflow
	// full): rows persist as JSONL and replay once the pool recovers. This is
	// the durability path that keeps usage_logs (the budget-calibration
	// ground truth) complete through DB degradation.
	usageSpool := handler.NewUsageSpool(cfg.Usage.SpoolDir, cfg.Usage.SpoolMaxBytes)
	handler.SetUsageSpool(usageSpool)
	// Replay flushes rounds DIRECTLY to the DB (one multi-values INSERT per
	// round — per-row commits cost one fsync round trip each and capped drain
	// at ~10 rows/s under live load) with ack semantics: a row leaves the
	// spool only after the batch returns nil. Bypassing the pool here is
	// deliberate — enqueue-success is not a DB ack.
	flushBatch := func(ctx context.Context, entries []*service.UsageEntry) error {
		return svcs.UsageSvc.LogBatchChecked(ctx, entries)
	}
	go handler.RunUsageSpoolReplay(appCtx, usageSpool, 30*time.Second, flushBatch)
	// ③ (r53) emergency overflow WAL: at the DB+WAL double-failure point the
	// in-flight row used to be a counted real loss. It now lands here
	// (fsync-durable, EventID-idempotent) and a second replay loop drains it
	// once the DB recovers. A real loss shrinks to disk failure; the
	// integrity block still engages on an actual loss. Armed only when the
	// main spool is on and the cap is positive.
	if cfg.Usage.SpoolDir != "" && cfg.Usage.SpoolEmergencyMaxBytes > 0 {
		emergencySpool := handler.NewUsageSpoolEmergency(cfg.Usage.SpoolDir, cfg.Usage.SpoolEmergencyMaxBytes)
		handler.SetUsageSpoolEmergency(emergencySpool)
		if emergencySpool != nil {
			go handler.RunUsageSpoolReplay(appCtx, emergencySpool, 30*time.Second, flushBatch)
		}
	}
	modelsHandler := handler.NewModelsHandler(db)

	// Whole-stream duration cap for SSE (0 = uncapped; see server.stream_max_duration)
	service.SetStreamMaxDuration(cfg.Server.StreamMaxDuration)
	// Stalled-stream cap: close an established SSE stream whose upstream went
	// silent (0 = disabled; see server.stream_idle_timeout).
	provider.SetStreamIdleTimeout(cfg.Server.StreamIdleTimeout)
	// First-frame deadline of a connected stream (0 = unbounded; see
	// server.stream_first_frame_timeout) and how often a stream still waiting
	// for that frame keeps the client's connection warm (0 = never; see
	// server.stream_keepalive_interval).
	service.SetStreamFirstFrameTimeout(cfg.Server.StreamFirstFrameTimeout)
	service.SetStreamKeepAliveInterval(cfg.Server.StreamKeepAliveInterval)
	// Non-streaming per-attempt cap (was a hardcoded 30s that failed every
	// long reasoning generation as a 502; see gateway.provider_timeout).
	service.SetPerProviderTimeout(cfg.Gateway.ProviderTimeout)
	// Per-host upstream connection cap (gateway.upstream_max_conns_per_host).
	// Only affects transports created after this point (provider registry
	if cfg.Server.WriteTimeout > 0 {
		slog.Warn("server.write_timeout is not applied: a global http.Server WriteTimeout would kill long SSE streams mid-flight. Use server.stream_max_duration / stream_idle_timeout to bound streams.")
	}

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	trustedProxies := cfg.Server.TrustedProxies
	if len(trustedProxies) > 0 {
		if err := r.SetTrustedProxies(trustedProxies); err != nil {
			// gin keeps its trusted set empty after a parse error: every client then looks like the proxy
			slog.Error("server.trusted_proxies not applied: each entry must be an IP address or CIDR; X-Forwarded-For is ignored until it is fixed", "error", err, "proxies", trustedProxies)
			trustedProxies = nil
		} else {
			slog.Warn("TrustedProxies configured — ensure only known proxy IPs are listed to prevent X-Forwarded-For spoofing", "proxies", trustedProxies)
		}
	} else {
		r.SetTrustedProxies(nil)
	}
	// CookieSecure asks the same question about the DIRECT peer: the mirror
	// holds exactly what the engine accepted, never more.
	if err := middleware.SetTrustedProxies(trustedProxies); err != nil {
		slog.Error("trusted proxies not mirrored for cookie security", "error", err, "proxies", trustedProxies)
		_ = middleware.SetTrustedProxies(nil)
	}
	// Must follow the trusted-proxy setup above: it reads ClientIP(). Behind
	// the compose ingress the safe default above makes every client the proxy.
	r.Use(middleware.ObserveProxyTrust())

	// Global middleware
	r.Use(func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 50<<20)
		c.Next()
	})
	r.Use(middleware.RequestID())
	r.Use(middleware.Tracing())
	r.Use(middleware.Recovery())
	// CORS allowlist from runtime settings (DB row > cors.allowed_origins): admin
	// edits hot-apply without restart.
	r.Use(middleware.CORSFromProvider(settingsProvider))
	r.Use(middleware.Logger())
	r.Use(middleware.Metrics())

	// Draining manager for graceful shutdown of in-flight gateway streams —
	// created before the routes: readiness reads it, so a pod that began its
	// shutdown stops being served before the pod is gone from the Service.
	dm := NewDrainingManager()

	// Health endpoint (no auth)
	r.GET("/health", healthCheck(db, dm))
	// /livez is process-liveness ONLY: always 200 while the process can serve
	// HTTP. Liveness probes MUST use this — pointing them at /health turns a
	// fleet-wide DB outage into a restart storm (pods are fine; the DB is
	// not). Readiness keeps /health (DB ping) so dependency failures DO
	// drain traffic from the pod. Redis is deliberately not probed: the
	// gateway serves fail-open when Redis is down (rate-limit semantics,
	// see D-020).
	r.GET("/livez", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "live"})
	})

	// Public OpenAPI spec — for Postman/codegen import. No auth, so it is
	// switched by apidocs.enabled: on for the deployments that publish their
	// contract, off in the delivery packages.
	registerAPIDocs(r, cfg.APIDocs.Enabled)

	// Prometheus metrics endpoint (requires gateway auth key). With no key it
	// refuses every request (fail closed) instead of answering unauthenticated
	// scrapers.
	if cfg.Gateway.AuthKey == "" {
		slog.Warn("gateway.auth_key is empty: /metrics (and pprof when CL_PPROF=1) refuses every request — set CL_GATEWAY_AUTH_KEY to expose them")
	}
	r.GET("/metrics", middleware.GatewayMetricsAuth(cfg.Gateway.AuthKey), gin.WrapH(promhttp.Handler()))

	// Ops diagnostics, env-gated (CL_PPROF=1): goroutine/heap dumps for live
	// incident debugging. Off by default; when enabled it MUST stay behind the
	// same auth as /metrics. pprofHandlers (imported above, blank) registers
	// the /debug/pprof/* handlers on http.DefaultServeMux.
	if os.Getenv("CL_PPROF") == "1" {
		auth := middleware.GatewayMetricsAuth(cfg.Gateway.AuthKey)
		r.GET("/debug/pprof/*any", auth, gin.WrapH(http.DefaultServeMux))
	}

	// NOTE: the gateway serves API traffic only. Frontend static files (admin SPA
	// + customer portal) are served by the reverse proxy (Caddy/nginx) or a
	// separate static server — the backend intentionally has no knowledge of any
	// frontend entry filename. See deployments/Caddyfile and README.

	// Commercial public route extension point (SSO login, callback, metadata)
	// Must run BEFORE login route registration so that commercial builds can
	// inject AuditSvc into deps for LoginHandler/ChangeForcedPasswordHandler.
	if ext.ExtraPublicRoutes != nil {
		ext.ExtraPublicRoutes(r, ext)
	}

	// Admin handlers — created after ExtraPublicRoutes so commercial builds can inject AuditSvc.
	templateRegistry := service.NewTemplateRegistry(db)
	var templateSync *service.TemplateRegistrySync
	if rdb != nil {
		templateSync = service.NewTemplateRegistrySync(rdb, templateRegistry, db)
	}
	handlers := admin.ProvideAdminHandlers(&admin.AdminDeps{
		DB:               db,
		RDB:              rdb,
		Repos:            repos,
		Svcs:             svcs,
		Resolver:         infra.Resolver,
		Registry:         infra.Registry,
		Health:           infra.Health,
		RetryBudget:      infra.RetryBudget,
		CacheSvc:         svcs.CacheSvc,
		SecretResolver:   secrets.SecretResolver,
		EncStore:         secrets.EncStore,
		DebugStore:       debugStore,
		Crypto:           cryptoProvider,
		Config:           cfg,
		Settings:         settingsProvider,
		AuditSvc:         ext.Deps.AuditSvc,
		TemplateRegistry: templateRegistry,
		TemplateSync:     templateSync,
		SsrfAllowlist:    ssrfAllowlistSvc,
	})

	// Wire registry sync: notify other instances on provider mutations,
	// subscribe for reload notifications from other instances.
	if infra.RegistrySync != nil {
		registrySyncFn := func(action, providerName string) {
			if action == "remove" {
				infra.RegistrySync.NotifyRemove(providerName)
			} else {
				infra.RegistrySync.NotifyReload(providerName)
			}
		}
		handlers.Provider.OnRegistryChange = registrySyncFn
		handlers.Onboarding.SetOnRegistryChange(registrySyncFn)
		// Audit item 1: Commit gates provider/model/key creation by the same
		// RBAC actions the individual CRUD routes use.
		handlers.Onboarding.SetAuthorizer(permCache)
		// Filing a key under a project is gated inside the key handler, since
		// it rides on the ordinary key create and update routes.
		handlers.Key.WithAuthorizer(permCache)
		// M1: model-mapping mutations broadcast invalidate_model; receiving
		// nodes drop that model's resolver routes (targeted, all orgs).
		modelChangeFn := func(modelName string) {
			infra.RegistrySync.NotifyModelInvalidated(modelName)
		}
		handlers.Model.OnModelChange = modelChangeFn
		handlers.Onboarding.SetOnModelChange(modelChangeFn)
		handlers.Provider.OnModelChange = modelChangeFn // plan-pool batch sync
		// M1/F-4 three-way flush on the RECEIVING node after a provider event:
		// registry (done by reloadProvider) + resolver routes + response
		// cache — without this, a provider switch (e.g. api_version) leaves
		// other nodes serving stale routes and cached pre-switch responses.
		infra.RegistrySync.OnModelInvalidated = infra.Resolver.InvalidateModel
		infra.RegistrySync.OnProviderApplied = func(string) {
			infra.Resolver.Invalidate()
			if svcs.CacheSvc != nil {
				svcs.CacheSvc.FlushAll(appCtx)
			}
		}
		go infra.RegistrySync.Start(appCtx)
	}
	// Circuit state across replicas: read where the fleet is before serving
	// a request — a replica that just scaled out must not start with every
	// circuit closed — then share each transition as it happens.
	if infra.CircuitSync != nil {
		if n := infra.CircuitSync.Load(appCtx); n > 0 {
			slog.Info("circuit_sync: adopted the fleet's open circuits", "count", n)
		}
		go infra.CircuitSync.Start(appCtx)
	}
	// 运行时熔断视图依赖（provider_health.go；无条件注入）
	handlers.Provider.SetHealthTracker(infra.Health)
	// 主动探测的结果与设置透出到 /providers/health 的 probes / health_probe。
	// 未启用时 store 为 nil：视图回退为空数组与设置里的默认值。
	handlers.Provider.SetProbeStore(healthProbeStore)
	handlers.Provider.SetProbeSettings(func() (bool, int) {
		rc := admin.LoadResilienceConfig(db)
		return rc.HealthProbeEnabled != 0, rc.HealthProbeInterval
	})
	// Plan-pool admin: account rows plus the quota windows and shared
	// cooldowns the account views read and the reset action clears.
	handlers.Provider.SetPlanPool(repos.ProviderAccountRepo, infra.AccountQuota, infra.AccountCooldowns)
	// Directed allocations are counted in the account views (000140).
	handlers.Provider.SetAccountAllocations(repos.ProviderAccountAllocRepo)
	// Hand the wired handlers to the overlay's ExtraRoutes: its key rotation
	// needs the provider handler's key storage and after-change hooks.
	ext.Deps.AdminHandlers = handlers
	// VCR recording/playback: construct fixture repo, enable on providers + mock.
	fixtureRepo := repository.NewFixtureRepo(db)
	handlers.Provider.SetFixtureStore(fixtureRepo)
	provider.SetGlobalFixtureStore(fixtureRepo)
	// TemplateRegistrySync: keep prompt-template cache consistent across instances.
	if templateSync != nil {
		go templateSync.Start(appCtx)
	}
	// Login endpoint (no auth, rate limited)
	// Registered after ExtraPublicRoutes so deps.AuditSvc is available.
	captchaGate := buildCaptchaGate(cfg.Captcha, rdb, []byte(cfg.Admin.JWTSecret))
	loginReadiness := admin.NewReadinessChecker(db, cfg)
	loginReadiness.SetSettingsProvider(settingsProvider)
	// Hot-swap the captcha config (runtime settings): enable/disable, trust
	// window, slider geometry. The HMAC secret is not swappable — trust
	// cookies survive config changes.
	settingsProvider.Subscribe(func(s *settings.Snapshot) {
		gateCfg, sliderCfg := captchaConfigsFrom(s.Captcha)
		captchaGate.ApplyConfig(gateCfg, sliderCfg)
	})
	// Captcha issue: pre-auth, image generation is ~2.2ms CPU each — a bot
	// farm can eat 10-20 cores issuing captchas even though failed LOGINS
	// are capped. U-16: per-IP issue limiter (30/min). It is a plain fixed
	// window on purpose: LoginRateLimit clears its counter on any 200, so
	// sharing it with login let one captcha-issue call reset the failed-login
	// counter (audit #4).
	r.GET("/admin/api/auth/captcha/issue", middleware.AdminRateLimit(rdb, 30, time.Minute, "captcha_issue:"), admin.CaptchaIssueHandler(captchaGate, repos.UserRepo, rdb))
	r.POST("/admin/api/auth/login", middleware.LoginRateLimit(rdb, 10, 15*time.Minute, "login"), admin.LoginHandler(repos.UserRepo, repos.TeamRepo, repos.RoleRepo, repos.OrgRepo, cfg.Admin, ext.Deps.AuditSvc, cryptoProvider, captchaGate, loginReadiness))
	r.POST("/admin/api/auth/logout", admin.LogoutHandler(cfg.Admin, ext.Deps.AuditSvc, rdb))

	// Lightweight auth endpoints (JWT required, exempt from rate limit)
	authGroup := r.Group("/admin/api")
	authGroup.Use(admin.JWTAuthMiddlewareWithRevocation(cfg.Admin, db, cryptoProvider, rdb))
	authGroup.Use(middleware.OrgResolve())
	{
		authGroup.GET("/version", func(c *gin.Context) {
			// Top-level fields kept for backward compatibility (additive-only:
			// `api` was added without moving them — see docs/api-versioning.md).
			c.JSON(200, gin.H{
				"version": version.Version,
				"commit":  version.Commit,
				"date":    version.Date,
				// API surface versions — independent of the build version so
				// clients can pin behavior, not releases. Gateway, admin API and
				// MCP each carry their own version; see docs/api-versioning.md.
				"api": gin.H{
					"gateway": "v1",
					"admin":   "v1",
					"mcp":     "1.0",
				},
			})
		})
		authGroup.GET("/deprecations", func(c *gin.Context) {
			c.JSON(200, gin.H{"data": apidoc.ActiveDeprecations})
		})
		authGroup.GET("/auth/permissions", handlers.Perms)
		// Verifying the current password makes this a password oracle for
		// anyone holding a session — bound like login (authGroup has no
		// group-level limiter).
		authGroup.POST("/auth/change-forced-password", middleware.AdminRateLimit(rdb, 10, time.Minute, "pwd:"), admin.ChangeForcedPasswordHandler(repos.UserRepo, repos.RoleRepo, repos.OrgRepo, repos.TeamRepo, cfg.Admin, ext.Deps.AuditSvc, cryptoProvider))
	}

	// Admin API (JWT auth + rate limit)
	adminGroup := r.Group("/admin/api")
	adminGroup.Use(admin.JWTAuthMiddlewareWithRevocation(cfg.Admin, db, cryptoProvider, rdb))
	adminGroup.Use(middleware.OrgResolve())
	// Audit item 2 extension: unified tenant-scope admission — Enterprise
	// orgless non-platform callers are denied on ALL tenant business routes
	// (model/key/usage/… treated org_id=0 as global in the repo layer);
	// self-service paths (user/preferences, user/profile) stay reachable;
	// Community/Pro and the platform admin are unaffected.
	adminGroup.Use(admin.OrgScopeGuard())
	adminGroup.Use(middleware.AdminRateLimit(rdb, 300, time.Minute, ""))
	adminGroup.Use(middleware.CSRFGuard())
	adminGroup.Use(middleware.GuardrailsRequest(guardrailSvc, ext.ToolObserver))
	{
		// Providers
		// Intentionally no RequireAction: read-only metadata endpoint, not sensitive.
		adminGroup.GET("/adapters", handlers.Provider.ListAdapters)
		// Protocol capability mirror (Phase-2 frontend card): registered
		// dialect params, effort-supporting api_versions — read-only view over
		// code-level tables, same no-RequireAction rationale.
		adminGroup.GET("/gateway/capabilities", admin.GatewayCapabilitiesHandler())
		// Census of unmodeled request fields and beta tokens: what clients
		// send that the gateway does not model, and what became of it.
		adminGroup.GET("/gateway/unknown-params", admin.UnknownParamsHandler(unknownParamRec))
		// 运行时熔断视图（2026-11-10）：内存态只读快照 + 管理员强制闭合（审计）
		adminGroup.GET("/providers/health", middleware.RequireAction(permCache, "provider:list"), handlers.Provider.Circuits)
		adminGroup.POST("/providers/health/reset", middleware.RequireAction(permCache, "provider:update"), handlers.Provider.ResetCircuit)
		adminGroup.GET("/providers", middleware.RequireAction(permCache, "provider:list"), handlers.Provider.List)
		adminGroup.POST("/providers", middleware.RequireAction(permCache, "provider:create"), handlers.Provider.Create)
		adminGroup.PUT("/providers/:id", middleware.RequireAction(permCache, "provider:update"), handlers.Provider.Update)
		adminGroup.DELETE("/providers/:id", middleware.RequireAction(permCache, "provider:delete"), handlers.Provider.Delete)
		adminGroup.POST("/providers/:id/test", middleware.RequireAction(permCache, "provider:test"), handlers.Provider.Test)
		adminGroup.GET("/providers/:id/models", middleware.RequireAction(permCache, "provider:list"), handlers.Provider.ListModels)
		// Stateful catalog enumeration for a SAVED provider: resolves the stored
		// api_key server-side (probe above is stateless by design — wizard time,
		// no stored key yet). Same action gate as the DB-mapping list beside it.
		adminGroup.POST("/providers/:id/models/remote", middleware.RequireAction(permCache, "provider:list"), handlers.Provider.ListRemoteModels)
		// Plan pools — Coding / Token Plan account pools (docs/design/
		// coding-token-plan-pool.md §9.2). Same RBAC actions as the provider
		// and model CRUD they extend; no license gate.
		adminGroup.GET("/providers/plan-presets", middleware.RequireAction(permCache, "provider:list"), handlers.Provider.ListPlanPresets)
		adminGroup.GET("/providers/:id/accounts", middleware.RequireAction(permCache, "provider:list"), handlers.Provider.ListAccounts)
		adminGroup.POST("/providers/:id/accounts", middleware.RequireAction(permCache, "provider:update"), handlers.Provider.CreateAccount)
		adminGroup.POST("/providers/:id/accounts/batch", middleware.RequireAction(permCache, "provider:update"), handlers.Provider.BatchCreateAccounts)
		adminGroup.PUT("/providers/:id/accounts/:accountId", middleware.RequireAction(permCache, "provider:update"), handlers.Provider.UpdateAccount)
		adminGroup.DELETE("/providers/:id/accounts/:accountId", middleware.RequireAction(permCache, "provider:update"), handlers.Provider.DeleteAccount)
		adminGroup.POST("/providers/:id/accounts/:accountId/test", middleware.RequireAction(permCache, "provider:test"), handlers.Provider.TestAccount)
		adminGroup.POST("/providers/:id/accounts/:accountId/reset-cooldown", middleware.RequireAction(permCache, "provider:update"), handlers.Provider.ResetAccountCooldown)
		adminGroup.POST("/providers/:id/models/batch-sync", middleware.RequireAction(permCache, "model:create"), handlers.Provider.BatchSyncModels)
		// Onboarding wizard. Probe is gated by provider:test — the stateless
		// upstream probe is the wizard's counterpart of POST /providers/:id/test
		// (audit item 1: no longer login-only). Commit checks the composed
		// provider/model/key creation actions per request inside the handler
		// (they depend on the submitted shape: reuse / keyless commits).
		adminGroup.POST("/providers/probe", middleware.RequireAction(permCache, "provider:test"), handlers.Onboarding.Probe)
		adminGroup.POST("/system/onboarding", handlers.Onboarding.Commit)

		// Models
		adminGroup.GET("/models", middleware.RequireAction(permCache, "model:list"), handlers.Model.List)
		adminGroup.POST("/models", middleware.RequireAction(permCache, "model:create"), handlers.Model.Create)
		adminGroup.PUT("/models/:id", middleware.RequireAction(permCache, "model:update"), handlers.Model.Update)
		adminGroup.DELETE("/models/:id", middleware.RequireAction(permCache, "model:delete"), handlers.Model.Delete)
		// Model catalog: one descriptive record per client-facing model name
		// (version, description, lifecycle) across the channels serving it.
		adminGroup.GET("/model-catalog", middleware.RequireAction(permCache, "model:list"), handlers.ModelCatalog.List)
		adminGroup.PUT("/model-catalog/:name", middleware.RequireAction(permCache, "model:update"), handlers.ModelCatalog.Update)
		adminGroup.DELETE("/model-catalog/:name", middleware.RequireAction(permCache, "model:update"), handlers.ModelCatalog.Delete)

		adminGroup.GET("/error-rules", middleware.RequireAction(permCache, "error_rule:list"), handlers.ErrorRule.List)
		adminGroup.POST("/error-rules", middleware.RequireAction(permCache, "error_rule:create"), handlers.ErrorRule.Create)
		adminGroup.PUT("/error-rules/:id", middleware.RequireAction(permCache, "error_rule:update"), handlers.ErrorRule.Update)
		adminGroup.DELETE("/error-rules/:id", middleware.RequireAction(permCache, "error_rule:delete"), handlers.ErrorRule.Delete)

		// Keys
		adminGroup.POST("/keys", middleware.RequireAction(permCache, "key:create"), handlers.Key.Create)
		adminGroup.GET("/keys", middleware.RequireAction(permCache, "key:list"), handlers.Key.List)
		// Key usage summary (governance): per-key real month-to-date aggregation
		// (COUNT + SUM(billable_cost)). Literal path on its own GET tree — gin
		// builds one tree per HTTP method, so PUT/DELETE /keys/:id never clash.
		adminGroup.GET("/keys/usage-summary", middleware.RequireAction(permCache, "key:list"), handlers.Usage.KeyUsageSummary)
		adminGroup.PUT("/keys/:id", middleware.RequireAction(permCache, "key:update"), handlers.Key.Update)
		adminGroup.DELETE("/keys/:id", middleware.RequireAction(permCache, "key:delete"), handlers.Key.Delete)
		adminGroup.POST("/keys/:id/regenerate", middleware.RequireAction(permCache, "key:regenerate"), handlers.Key.Regenerate)
		adminGroup.POST("/keys/import", middleware.RequireAction(permCache, "key:import"), handlers.Key.Import)
		adminGroup.POST("/keys/transfer", middleware.RequireAction(permCache, "key:update"), handlers.Key.Transfer)

		// Usage. Three kinds of reader: the rows (usage:list), one row with its
		// content (usage:detail), the aggregates (usage:stats). The trend and
		// distribution charts are aggregates, but whoever reads the rows has
		// always had them: either action opens them. A summary viewer — the role
		// that is shown aggregates only — holds usage:stats and neither of the
		// other two.
		adminGroup.GET("/usage", middleware.RequireAction(permCache, "usage:list"), handlers.Usage.List)

		adminGroup.GET("/usage/stats", middleware.RequireAction(permCache, "usage:stats"), handlers.Usage.Stats)
		// Plan-pool operations panel (docs/design/coding-token-plan-pool.md §9.2).
		adminGroup.GET("/usage/plan-summary", middleware.RequireAction(permCache, "usage:stats"), handlers.Usage.PlanSummary)
		trendReader := middleware.RequireAnyAction(permCache, "usage:stats", "usage:list")
		adminGroup.GET("/usage/daily", trendReader, handlers.Usage.DailyTrend)
		adminGroup.GET("/usage/models", trendReader, handlers.Usage.ModelDistribution)
		adminGroup.GET("/usage/templates", trendReader, handlers.Usage.TemplateStats)
		adminGroup.GET("/usage/reconciliation", middleware.RequireAction(permCache, "usage:stats"), handlers.Usage.ReconciliationPreview)
		adminGroup.GET("/usage/reconciliation/export", middleware.RequireAction(permCache, "usage:stats"), handlers.Usage.ReconciliationExport)
		adminGroup.GET("/usage/sessions", trendReader, handlers.Usage.Sessions)
		adminGroup.GET("/usage/team-stats", middleware.RequireAction(permCache, "usage:stats"), handlers.Usage.TeamStats)
		adminGroup.GET("/usage/attribution", middleware.RequireAction(permCache, "usage:stats"), handlers.Usage.Attribution)
		adminGroup.GET("/usage/:id", middleware.RequireAction(permCache, "usage:detail"), handlers.Usage.Get)
		adminGroup.GET("/routing/stats", middleware.RequireAction(permCache, "routing:stats"), handlers.Routing.Stats)

		// Guardrails (Community baseline)
		guardrailHandler := admin.NewGuardrailHandler(db, guardrailSvc, ext.Deps.AuditSvc)
		guardrailHandler.RegisterPromptSecurity(adminGroup, middleware.RequireAction(permCache, "guardrail:list"), middleware.RequireAction(permCache, "guardrail:update"), middleware.RequireAction(permCache, "key:update"))
		adminGroup.GET("/guardrails", middleware.RequireAction(permCache, "guardrail:list"), guardrailHandler.List)
		adminGroup.POST("/guardrails", middleware.RequireAction(permCache, "guardrail:create"), guardrailHandler.Create)
		adminGroup.PUT("/guardrails/:id", middleware.RequireAction(permCache, "guardrail:update"), guardrailHandler.Update)
		adminGroup.DELETE("/guardrails/:id", middleware.RequireAction(permCache, "guardrail:delete"), guardrailHandler.Delete)
		// M3-A versioning: history (sanitized) + rollback-as-new-version, same
		// RBAC actions as rule list/update.
		adminGroup.GET("/guardrails/versions", middleware.RequireAction(permCache, "guardrail:list"), guardrailHandler.Versions)
		adminGroup.POST("/guardrails/:id/rollback", middleware.RequireAction(permCache, "guardrail:update"), guardrailHandler.Rollback)
		adminGroup.POST("/guardrails/:id/copy", middleware.RequireAction(permCache, "guardrail:create"), guardrailHandler.CopyRule)
		adminGroup.POST("/guardrails/:id/test", middleware.RequireAction(permCache, "guardrail:test"), guardrailHandler.Test)
		adminGroup.GET("/guardrails/stats", middleware.RequireAction(permCache, "guardrail:list"), guardrailHandler.Stats)
		adminGroup.GET("/guardrails/config", middleware.RequireAction(permCache, "guardrail:list"), guardrailHandler.GetConfig)
		adminGroup.PUT("/guardrails/config", middleware.RequireAction(permCache, "guardrail:update"), guardrailHandler.UpdateConfig)

		// Behavior baseline anomalies (M2, frozen v4.0 D4 — ledger CRUD is
		// Community mechanism; action bits are Pro-tier so Community builds 403).
		// observe-only: confirm/dismiss are terminal verdicts + tolerance feedback
		// (D10/D14), never enforcement.
		behaviorHandler := admin.NewBehaviorHandler(db, ext.Deps.AuditSvc, func() bool { return settingsProvider.Behavior().Enabled })
		adminGroup.GET("/behavior/anomalies", middleware.RequireAction(permCache, "behavior:view"), behaviorHandler.ListAnomalies)
		adminGroup.GET("/behavior/anomalies/:id", middleware.RequireAction(permCache, "behavior:view"), behaviorHandler.GetAnomaly)
		adminGroup.GET("/behavior/coverage", middleware.RequireAction(permCache, "behavior:view"), behaviorHandler.Coverage)
		adminGroup.GET("/behavior/status", middleware.RequireAction(permCache, "behavior:view"), behaviorHandler.Status)
		adminGroup.POST("/behavior/anomalies/:id/confirm", middleware.RequireAction(permCache, "behavior:manage"), behaviorHandler.Confirm)
		adminGroup.POST("/behavior/anomalies/:id/dismiss", middleware.RequireAction(permCache, "behavior:manage"), behaviorHandler.Dismiss)
		// M3 反馈闭环：行为指纹候选复核（人在环；approve 不自动生效，D2）。
		adminGroup.GET("/behavior/fingerprints", middleware.RequireAction(permCache, "behavior:view"), behaviorHandler.ListFingerprints)
		adminGroup.POST("/behavior/fingerprints/:id/approve", middleware.RequireAction(permCache, "behavior:manage"), behaviorHandler.ApproveFingerprint)
		adminGroup.POST("/behavior/fingerprints/:id/retire", middleware.RequireAction(permCache, "behavior:manage"), behaviorHandler.RetireFingerprint)

		// Playground (community-core) — interactive testing for all modes
		// (chat/stream/image/tts/stt/video/responses). Multimodal modes
		// capability-probe providers via type assertion.
		playgroundHandler := admin.NewPlaygroundHandler(infra.Resolver, svcs.UsageSvc, svcs.LatencySvc, svcs.ActiveTracker, infra.RetryBudget, guardrailSvc, videoTaskSvc)
		// 与网关同一分类器（漏注会让试验场路径的确定性 4xx 不触发容灾切换——语义分叉）
		playgroundHandler.SetClassifier(infra.Classifier)
		pg := adminGroup.Group("/playground")
		// Playground traffic consumes team/org budgets (identity from JWT
		// context: team_id/org_id). Key-level budget/calls don't apply — no API key.
		pg.Use(middleware.AdminBudgetCheck(svcs.BudgetSvc, teamCache, orgCache))
		pg.Use(middleware.AdminReportBudgetUsage(svcs.BudgetSvc, svcs.BudgetAlertSvc, teamCache, orgCache))
		pg.POST("/chat", middleware.RequireAction(permCache, "playground:use"), playgroundHandler.Chat)
		// The streaming routes hold their request for the whole response: one
		// shared per-user in-flight cap bounds what a single user can pin
		// (audit #19).
		pgStreamLimit := middleware.UserConcurrencyLimit(middleware.PlaygroundUserStreamLimit)
		pg.POST("/stream", middleware.RequireAction(permCache, "playground:use"), pgStreamLimit, playgroundHandler.StreamChat)
		pg.POST("/image", middleware.RequireAction(permCache, "playground:use"), playgroundHandler.ImageGenerate)
		pg.POST("/tts", middleware.RequireAction(permCache, "playground:use"), playgroundHandler.TextToSpeech)
		pg.POST("/transcribe", middleware.RequireAction(permCache, "playground:use"), playgroundHandler.Transcribe)
		pg.POST("/translate", middleware.RequireAction(permCache, "playground:use"), playgroundHandler.Translate)
		pg.POST("/video", middleware.RequireAction(permCache, "playground:use"), playgroundHandler.VideoGenerate)
		pg.GET("/video/:taskId", middleware.RequireAction(permCache, "playground:use"), playgroundHandler.GetVideoStatus)
		pg.POST("/responses", middleware.RequireAction(permCache, "playground:use"), pgStreamLimit, playgroundHandler.Responses)

		// Prompt templates (context engineering). Super-admin only (AdminExclusiveActions).
		adminGroup.GET("/templates", middleware.RequireAction(permCache, "template:list"), handlers.Templates.List)
		adminGroup.POST("/templates", middleware.RequireAction(permCache, "template:create"), handlers.Templates.Create)
		adminGroup.GET("/templates/:id", middleware.RequireAction(permCache, "template:list"), handlers.Templates.Get)
		adminGroup.PUT("/templates/:id", middleware.RequireAction(permCache, "template:update"), handlers.Templates.Update)
		adminGroup.DELETE("/templates/:id", middleware.RequireAction(permCache, "template:delete"), handlers.Templates.Delete)
		adminGroup.POST("/templates/:id/preview", middleware.RequireAction(permCache, "template:list"), handlers.Templates.Preview)

		// System info (self-service, no RequireAction)
		adminGroup.GET("/system/info", handlers.System.Info)
		// Config doctor: readiness report (self-service, no RequireAction —
		// every viewer should see deployment health, like /system/info).
		adminGroup.GET("/system/readiness", handlers.Readiness.Report)
		// Runtime operational config: DB-backed settings with hot-apply
		// (Community-owned — replaces the frontend's dependency on the
		// Pro-only /system/settings aggregate).
		adminGroup.GET("/system/config", middleware.RequireAction(permCache, "system:view"), handlers.System.GetConfig)
		adminGroup.PUT("/system/config", middleware.RequireAction(permCache, "system:update"), handlers.System.UpdateConfig)
		// Installation summary: the install-time parameters, their effective
		// values and how each is locked. Secrets are reported as status only.
		adminGroup.GET("/system/install-summary", middleware.RequireAction(permCache, "system:view"), handlers.System.GetInstallSummary)
		// SSRF internal allowlist (B5): hot-reload without restart. Writes are
		// platform-admin only (RequireAction + handler-side IsAdmin); reads
		// follow the same system:view gate as the rest of system config.
		adminGroup.GET("/system/ssrf-allowlist", middleware.RequireAction(permCache, "system:view"), handlers.SsrfAllowlist.Get)
		adminGroup.PUT("/system/ssrf-allowlist", middleware.RequireAction(permCache, "system:update"), handlers.SsrfAllowlist.Put)
		adminGroup.DELETE("/system/ssrf-allowlist", middleware.RequireAction(permCache, "system:update"), handlers.SsrfAllowlist.Delete)
		// Sensitive-op re-authentication (password → short-lived single-use
		// token, user-bound, rate-limited; consumed by PUT/DELETE above).
		adminGroup.POST("/system/ssrf-allowlist/reauth", middleware.RequireAction(permCache, "system:update"), handlers.SsrfAllowlist.Reauth)
		// First-run setup wizard persistence (system_settings KV rows).
		adminGroup.POST("/system/setup/apply", middleware.RequireAction(permCache, "system:update"), handlers.Setup.Apply)
		adminGroup.POST("/system/setup/skip", middleware.RequireAction(permCache, "system:update"), handlers.Setup.Skip)
		// Verifying the old password makes this a password oracle for anyone
		// holding an admin session — the same per-user budget as the self-service
		// endpoint, which it shares through the key prefix.
		adminGroup.POST("/system/password", middleware.AdminRateLimit(rdb, 10, time.Minute, "pwd:"), middleware.RequireAction(permCache, "system:password"), handlers.System.ChangePassword)
		// Content-log toggle — community-core setting; the aggregate
		// /system/settings endpoint stays in the Pro overlay.
		adminGroup.GET("/system/content-log", middleware.RequireAction(permCache, "system:view"), handlers.System.GetContentLog)
		adminGroup.PUT("/system/content-log", middleware.RequireAction(permCache, "system:update"), handlers.System.UpdateContentLog)

		// License
		adminGroup.GET("/license/status", middleware.RequireAction(permCache, "license:view"), handlers.License.Status)
		// User preferences (self-service, no RequireAction)
		adminGroup.GET("/user/preferences", handlers.Preferences.Get)
		adminGroup.PUT("/user/preferences", handlers.Preferences.Update)

		// Self-service profile (个人中心资料：邮箱/注册时间/最近登录 + 自助改 display_name/email)
		profileHandler := admin.NewProfileHandler(repos.UserRepo, ext.Deps.AuditSvc)
		adminGroup.GET("/user/profile", profileHandler.Get)
		adminGroup.PUT("/user/profile", profileHandler.Update)

		// Debug
		adminGroup.GET("/debug/entries", middleware.RequireAction(permCache, "debug:list"), handlers.Debug.List)
		adminGroup.GET("/debug/config", middleware.RequireAction(permCache, "debug:list"), handlers.Debug.GetDebugConfig)
		adminGroup.PUT("/debug/config", middleware.RequireAction(permCache, "debug:clear"), handlers.Debug.UpdateDebugConfig)
		adminGroup.GET("/debug/entries/:seq", middleware.RequireAction(permCache, "debug:list"), handlers.Debug.Get)
		adminGroup.POST("/debug/entries/:seq/replay", middleware.RequireAction(permCache, "debug:list"), handlers.Debug.Replay)
		adminGroup.DELETE("/debug/entries", middleware.RequireAction(permCache, "debug:clear"), handlers.Debug.Clear)

		// PAT management (self-service scoped tokens)
		patSvc := service.NewPatService(repos.PatTokenRepo)
		patHandler := admin.NewPATAdminHandler(patSvc, repos.PatTokenRepo, repos.RoleRepo, ext.Deps.AuditSvc)
		adminGroup.GET("/pats", middleware.RequireAction(permCache, "pat:manage"), patHandler.List)
		adminGroup.POST("/pats", middleware.RequireAction(permCache, "pat:manage"), patHandler.Create)
		adminGroup.DELETE("/pats/:id", middleware.RequireAction(permCache, "pat:manage"), patHandler.Revoke)

		// PAT read-only routes — explicit allowlist group (design: default-deny).
		// No JWT/CSRF/OrgResolve: PATAuthMiddleware resolves identity from the
		// token itself (org_id=0 for Phase 1 admin-only); header-only auth
		// blocks CSRF.
		//
		// Rate-limit ordering note: the group-level limiter runs before the
		// route-level PATAuthMiddleware, so no user_id is in the context and
		// the limit key falls back to ClientIP. This is accepted: per-IP
		// limiting suits single-IP agents and avoids coupling the limiter to
		// auth middleware order.
		patReadHandler := admin.NewPATReadHandler(admin.PATReadDeps{
			KeyLister:   svcs.KeySvc,
			UsageSummer: &admin.GormUsageSummer{DB: db},
			UsageAgg:    &admin.GormUsageAggregator{DB: db},
			BudgetSpent: svcs.BudgetSvc,
			Health:      infra.Health,
			Version:     version.Version,
		})
		patGroup := r.Group("/admin/api/pat")
		patGroup.Use(middleware.AdminRateLimit(rdb, 60, time.Minute, "pat:"))
		// Audit runs after PATAuthMiddleware (route-level) in the chain, so
		// pat_id is already in the context when its c.Next() returns.
		// Pass a bare nil when AuditSvc is absent (Community): a nil
		// *service.AuditService inside the AuditLogger interface is not == nil.
		var patAuditSvc middleware.AuditLogger
		if ext.Deps.AuditSvc != nil {
			patAuditSvc = ext.Deps.AuditSvc
		}
		patGroup.Use(middleware.PATAudit(patAuditSvc))
		// The PAT chain refuses a disabled organization only through this
		// capability of the resolver it is handed.
		var _ middleware.PATOrgStatusResolver = repos.OrgRepo
		{
			patGroup.GET("/keys", middleware.PATAuthMiddlewareScoped(patSvc, repos.UserRepo, repos.OrgRepo, repos.TeamRepo, "key:list"), middleware.RequireAction(permCache, "key:list"), patReadHandler.Keys)
			patGroup.GET("/usage/summary", middleware.PATAuthMiddlewareScoped(patSvc, repos.UserRepo, repos.OrgRepo, repos.TeamRepo, "usage:list"), middleware.RequireAction(permCache, "usage:list"), patReadHandler.Usage)
			patGroup.GET("/budgets/status", middleware.PATAuthMiddlewareScoped(patSvc, repos.UserRepo, repos.OrgRepo, repos.TeamRepo, "budget:read"), middleware.RequireAction(permCache, "budget:read"), patReadHandler.Budgets)
			patGroup.GET("/health", middleware.PATAuthMiddlewareScoped(patSvc, repos.UserRepo, repos.OrgRepo, repos.TeamRepo, "health:read"), middleware.RequireAction(permCache, "health:read"), patReadHandler.Health)
		}

		// Commercial route extension point
		if ext.ExtraRoutes != nil {
			slog.Info("registering extra admin routes via extension point")
			ext.ExtraRoutes(adminGroup, ext)
		}
	}

	// Gateway endpoints (auth + model permission + rate limit)
	gwGroup := r.Group("/")
	gwGroup.Use(dm.Middleware())
	// Ledger-integrity gate (usage.loss_policy=block, decided 2026-10-19):
	// mounted FIRST so a DB+WAL double failure rejects new billable requests
	// before any upstream work; in-flight responses are untouched. r34:
	// state-file persistence restores an unfixed block across restarts, and
	// the active prober re-proves durability (WAL accept + DB commit of a
	// zero-cost probe row) so an idle blocked gateway still recovers.
	billingintegrity.SetStateFile(cfg.Usage.IntegrityStateFile)
	billingintegrity.Configure(cfg.Usage.LossPolicy)
	billingintegrity.SetProber(func() error { return handler.ProbeUsageDurability(svcs.UsageSvc) })
	billingintegrity.StartProber()
	gwGroup.Use(middleware.BillingIntegrityGate())
	// API version stamp + deprecation headers (X-API-Version, Deprecation,
	// Sunset — see docs/api-versioning.md). Mounted first so even aborted
	// chain responses carry the headers.
	gwGroup.Use(middleware.APIVersion("v1", func() []apidoc.Deprecation {
		return apidoc.ActiveDeprecations
	}))
	// Failure-row logging must precede auth so rejected requests (401/429)
	// are still recorded; it never touches the body.
	gwGroup.Use(middleware.UsageLog(svcs.UsageSvc))
	// Inbound User-Agent, kept on the request context for upstream header
	// policies in passthrough mode (plan pools). Header-only; mounted before
	// the handlers derive their own request contexts from it.
	gwGroup.Use(middleware.ClientUserAgent())
	gwGroup.Use(middleware.AuthFailureLimit(rdb, 20, 15*time.Minute, ""))
	// Auth is header-only (x-api-key / Authorization / X-Replay-Token), so it
	// runs BEFORE anything buffers the body or takes a concurrency slot.
	// Mounted after ReadBodyWithBudget, an unauthenticated client could hold a
	// slot and up to 10MiB per connection for the whole ReadTimeout while its
	// body was read ahead of the credential check (audit #5); ContextAssembler
	// likewise answered template lookups before any credential was verified
	// (audit #22). gateway_chain_order_test.go pins this ordering.
	gwGroup.Use(middleware.Auth(cfg.Gateway.AuthKey, svcs.KeySvc, rdb, ext.IPPolicy, ext.KeyWindowPolicy, orgCache))
	// Right after Auth, so a request refused further down the chain still
	// carries its attribution on the usage row the failure logger writes.
	gwGroup.Use(middleware.AttributionResolve(teamCache))
	concurrencyLimit := cfg.Gateway.ConcurrencyLimit
	if concurrencyLimit <= 0 {
		concurrencyLimit = 2000
	}
	// Auth runs first, so the key is known here and can be held to its own
	// in-flight cap (audit #18); both tenant levels are off unless configured.
	gwGroup.Use(middleware.TenantConcurrencyLimit(concurrencyLimit, cfg.Gateway.KeyConcurrencyLimit, cfg.Gateway.OrgConcurrencyLimit))
	if cfg.Gateway.InflightBodyBudgetBytes <= 0 {
		// U-23: 0 means EXPLICITLY DISABLED (no aggregate inbound-body cap) —
		// make that loud and observable instead of silent: the metric reports
		// 0 and this warning is greppable. Default stays 0 (a numeric default
		// is a per-host memory decision; see deployment docs).
		slog.Warn("gateway.inflight_body_budget_bytes=0: in-flight request-body budget DISABLED — aggregate inbound memory is unbounded up to concurrency × per-request caps")
	}
	gwGroup.Use(middleware.ReadBodyWithBudget(10<<20,
		middleware.NewInflightBodyBudget(cfg.Gateway.InflightBodyBudgetBytes),
		cfg.Gateway.InflightMultipartReserveBytes))
	// Template assembly needs the buffered body and must only run for
	// authenticated callers (its 404/400 responses used to be a pre-auth
	// oracle for template names and variable schemas — audit #22).
	gwGroup.Use(middleware.ContextAssembler(templateRegistry, ext.AssemblerHook))
	// Upstream request-id tap: mounted after auth/limits (early-rejected
	// requests never pay for the tap) and directly before debug.Middleware —
	// like the debug collector it rides the request context the outbound
	// transport reads, but it is not a debug feature: every usage row
	// carries the last upstream attempt's request id back.
	gwGroup.Use(middleware.UpstreamRequestIDTap())
	gwGroup.Use(debug.Middleware(debugStore))
	gwGroup.Use(middleware.RequireModel())
	gwGroup.Use(middleware.OrgResolve())
	// Routing-rule traits (000141): org_id is known here, and the guardrail
	// reroute below pins its zone on the same request state holder, before
	// any rule can.
	gwGroup.Use(middleware.RoutingTraits(infra.RuleEngine))
	gwGroup.Use(middleware.GuardrailsRequest(guardrailSvc, ext.ToolObserver))
	gwGroup.Use(middleware.RateLimitFromProvider(rdb, settingsProvider, teamCache, orgCache))
	// BudgetCheck before TPMLimit: a budget-rejected request must not make a
	// TPM reservation (the aborting chain never reaches ReportTokens).
	gwGroup.Use(middleware.BudgetCheck(svcs.BudgetSvc, teamCache, orgCache, projectCache))
	// The budget settle wraps the limiter, not the other way round: a request
	// the limiter refuses has the call it reserved at admission handed back by
	// the settle that unwinds around it (ReportBudgetUsage refunds an aborted
	// chain). Mounted after the limiter it never ran for such a request, and
	// the call stayed spent.
	gwGroup.Use(middleware.ReportBudgetUsage(svcs.BudgetSvc, svcs.BudgetAlertSvc, teamCache, orgCache, projectCache))
	gwGroup.Use(middleware.TPMLimitFromProvider(rdb, settingsProvider, teamCache, orgCache))
	gwGroup.Use(middleware.ReportTokens(rdb, orgCache))
	// Cache INNERMOST, above the handlers (r63 probe defect): a HIT aborts
	// the rest of the chain, so it may only cut off handler execution.
	// Mounted here every HIT still passes auth → rate limit → BudgetCheck
	// admission (an over-budget key is rejected even for a cached body), its
	// reservation settles via the unwinding ReportBudgetUsage from the
	// tokens+prices restored by the HIT path, and the biller writes exactly
	// one durable cache_hit ledger row per served request.
	// M3.4 pre-cache admission (design §2): parameter/beta-header rules must
	// run BEFORE every replayable early-return — a cached response may never
	// bypass the current rules. Scope-limited to the two chat endpoints.
	// Unknown-param census: opens the per-request observation before admission
	// and reports it when the request is over — including what admission refused.
	// The routing rules' verdict is part of the cache key: an answer produced
	// under one decision is never served for a request the rules route
	// differently (000141).
	gwGroup.Use(middleware.UnknownParams(unknownParamRec))
	gwGroup.Use(middleware.Admission())
	gwGroup.Use(middleware.Cache(svcs.CacheSvc, cryptoProvider, guardrailSvc, handler.NewCacheHitBiller(svcs.UsageSvc), infra.RuleEngine))
	// RoutingStats (per-minute Redis hashes) removed: it was write-only —
	// /admin/routing/stats reads usage_logs directly. Reintroduce with a reader
	// if minute-level routing telemetry is needed.
	// Commercial middleware extension point
	for _, mw := range ext.ExtraMiddlewares {
		mw(gwGroup, ext)
	}

	{
		// Every gateway route is inside an API key's allowed_routes scope (the
		// route type follows the protocol family, as in the commercial
		// extension routes) — except the model listing, which filters by
		// allowed_models instead. gateway_route_scope_test.go fails when a new
		// route ships with neither.
		gwGroup.POST("/v1/messages", middleware.RequireRoute("anthropic"), anthropicHandler.HandleMessages)
		gwGroup.POST("/v1/chat/completions", middleware.RequireRoute("openai"), openaiHandler.HandleChatCompletions)
		gwGroup.POST("/v1/responses", middleware.RequireRoute("openai"), responsesHandler.HandleResponses)
		gwGroup.GET("/v1/models", modelsHandler.ListModels)
		gwGroup.POST("/v1/videos", middleware.RequireRoute("openai"), videoHandler.CreateVideo)
		gwGroup.GET("/v1/videos/:id", middleware.RequireRoute("openai"), videoHandler.GetVideo)
		gwGroup.GET("/v1/videos/:id/content", middleware.RequireRoute("openai"), videoHandler.GetVideoContent)

		// Commercial gateway route extension point — inject multimodal/new-protocol
		// public endpoints (e.g. /v1/images/generations, /v1/audio/*, /v1/embeddings, /v1/batch).
		// Routes registered here inherit the full gwGroup middleware chain.
		if ext.ExtraGatewayRoutes != nil {
			ext.ExtraGatewayRoutes(gwGroup, ext)
		}
	}

	// Self-service usage query: key holders read their own real-time quota.
	// Lightweight group — only gateway Auth (no cache/guardrail/budget middleware).
	usageGroup := r.Group("/")
	usageGroup.Use(middleware.APIVersion("v1", func() []apidoc.Deprecation {
		return apidoc.ActiveDeprecations
	}))
	// U-17 + audit item 10: share the gateway group's per-IP auth-failure
	// budget (same prefix/params) so scanning EITHER surface throttles the IP —
	// and mount the limit BEFORE Auth: a blocked IP must not trigger the
	// credential lookup at all (previously mounted after Auth, the check could
	// never fire for invalid credentials on this surface).
	usageGroup.Use(middleware.AuthFailureLimit(rdb, 20, 15*time.Minute, ""))
	usageGroup.Use(middleware.Auth(cfg.Gateway.AuthKey, svcs.KeySvc, rdb, ext.IPPolicy, ext.KeyWindowPolicy, orgCache))
	// Auth never writes org_id — only OrgResolve derives it from the key.
	// Without it the template catalog's org filter saw 0 ("no filter") and
	// listed every tenant's templates to any key holder (audit #27).
	usageGroup.Use(middleware.OrgResolve())
	usageGroup.GET("/v1/usage", usageQueryHandler.GetUsage)
	// Portal self-service API: same auth, but returns the portal-owned clean
	// contract (decoupled from /v1/usage internal shape). See PortalUsageHandler.
	usageGroup.GET("/portal/api/usage", portalUsageHandler.GetUsage)
	// Consumer discovery: key holders list available prompt templates (metadata only,
	// prompt content stays server-side) + ready-to-use curl examples. See §B.
	usageGroup.GET("/v1/templates", templateCatalogHandler.List)

	// MCP gateway route extension point (independent route group from gwGroup)
	if cfg.MCP.Enabled && ext.ExtraMCPRoutes != nil {
		mcpGroup := r.Group("/mcp")
		// The MCP entry records auth failures into the same per-IP counter as
		// the gateway (mcp.MCPAuth), so it sits behind the same lock.
		mcpGroup.Use(middleware.AuthFailureLimit(rdb, 20, 15*time.Minute, ""))
		ext.ExtraMCPRoutes(mcpGroup, ext)
	}

	// Commercial engine-level routes (docs, etc.)
	if ext.ExtraEngineRoutes != nil {
		ext.ExtraEngineRoutes(r, ext)
	}

	addr := fmt.Sprintf(":%d", cfg.Server.Port)
	readHeaderTimeout := 15 * time.Second
	if cfg.Server.ReadTimeout > 0 && cfg.Server.ReadTimeout < readHeaderTimeout {
		readHeaderTimeout = cfg.Server.ReadTimeout
	}
	// Per-WRITE deadline for response bodies (acceptance blocker 3): with
	// WriteTimeout=0 a client that keeps the connection open but never reads
	// blocks the handler's SSE Write/Flush FOREVER — a request-context
	// deadline cannot unblock a parked TCP write. The wrapper below arms a
	// write deadline before every Write/Flush on the REAL connection
	// (http.ResponseController), so a stalled consumer surfaces as a write
	// error and the handler, admission slot, upstream stream and billing
	// resources all unwind. Slow-but-alive readers are unaffected: each
	// individual write completes as the socket drains. 0 disables (legacy).
	streamWriteTimeout := cfg.Server.StreamWriteTimeout
	srv := &http.Server{
		Addr:              addr,
		Handler:           sseDeadlineWrap(r, streamWriteTimeout),
		ReadTimeout:       cfg.Server.ReadTimeout,
		ReadHeaderTimeout: readHeaderTimeout, // slowloris header holding must not occupy a conn for the full ReadTimeout
		IdleTimeout:       90 * time.Second,  // keep-alive idling must not be bounded by ReadTimeout (30s default churns connections)
		WriteTimeout:      0,                 // intentionally 0 — the per-write deadline above is the bounded-write policy
	}

	// Cleanup expired key hashes every 10 minutes
	// Budget calibration every hour
	go svcs.BudgetCalSvc.Run(appCtx)

	// U-13: renew the mcp_tool_call_logs partition horizon (start + daily).
	// The maintenance method existed but had ZERO production callers — from
	// 2027-01 inserts would pile into p_future with no warning. Dialects:
	// pg/kingbase add partitions idempotently; sqlite's implementation is
	// archive cleanup (harmless to call). usage_logs' months are renewed on
	// the same schedule (partitions.go); on PostgreSQL the table is
	// partitioned from the start.
	go func() {
		ensure := func() {
			ctx, cancel := context.WithTimeout(appCtx, 2*time.Minute)
			defer cancel()
			if err := dia.EnsureMonthlyPartitions(ctx, db, "mcp_tool_call_logs", 6); err != nil {
				slog.Error("partition renewal failed (mcp_tool_call_logs) — inserts may fail when the horizon is reached", "error", err)
			}
			if err := renewUsageLogsPartitions(ctx, db, dia); err != nil {
				slog.Error("partition renewal failed (usage_logs) — rows of a month without a partition land in the default partition, where no month can be dropped whole", "error", err)
			}
		}
		ensure()
		t := time.NewTicker(24 * time.Hour)
		defer t.Stop()
		for {
			select {
			case <-appCtx.Done():
				return
			case <-t.C:
				ensure()
			}
		}
	}()
	// DataLens aggregation background goroutine
	if cfg.DataLens.Enabled {
		// U-11: the aggregation SQL is Postgres-dialect ($N placeholders,
		// expression-target ON CONFLICT ... EXCLUDED). SQLite has no
		// expression conflict targets — refuse to start the loop there
		// instead of erroring every cycle.
		if n := dia.Name(); n != "postgres" && n != "kingbase" {
			slog.Error("DataLens aggregation requires PostgreSQL/Kingbase (aggregation SQL uses $N placeholders and expression ON CONFLICT targets); DataLens disabled on this dialect", "dialect", n)
		} else {
			// A usage_logs that is not partitioned is said once by its renewal
			// (internal/usagepart.Renew), which also runs when DataLens is off;
			// a retention that cannot act on it is said by the retention itself.
			// Retention day counts hot-reload via runtime settings (interval /
			// lookback / enabled stay boot-pinned, labeled restart-required).
			svcs.DataLensAggSvc.SetSettingsProvider(settingsProvider)
			// One scheduled cycle per interval across the fleet (docs/design/
			// stateless-scale-out.md §3.3): the holder keeps the lock for the
			// interval, so a replica that ticks later in the same interval skips —
			// replicas are rarely started together, so their ticks rarely coincide.
			// The TTL stops just short of the interval: expired by the holder's
			// next tick, free for whichever replica ticks first after that.
			if rdb != nil {
				interval, _ := time.ParseDuration(cfg.DataLens.Agg.Interval)
				if interval <= 0 {
					interval = time.Hour
				}
				hold := interval - 2*time.Second
				if hold < interval/2 {
					hold = interval / 2
				}
				svcs.DataLensAggSvc.SetScheduledRunLock(service.RedisRunLock(rdb, "datalens:aggregate", hold))
			}
			go svcs.DataLensAggSvc.Run(appCtx)
		}
	}
	// Behavior baseline aggregation M1 (docs/plans/2026-11-19-behavior-baseline-defense.md,
	// frozen v4.0). Background-only per D6: rollups/baselines are computed off the
	// request path entirely; unlike DataLens this aggregation is portable SQL
	// (WHERE range + Go-side bucketing, D9), so it runs on every dialect.
	// 学习开关=运行时设置（settings.behavior_enabled,页面热切换,yaml 值为基线默认）
	// ——循环常驻,每 tick 读快照,关=本轮静默跳过。
	go behavior.Run(appCtx, db, func() bool { return settingsProvider.Behavior().Enabled })
	// Update cache size gauge periodically via approximate counter
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				stats := svcs.CacheSvc.QuickStats(appCtx)
				middleware.RecordCacheSize(float64(stats.TotalEntries))
				for _, ms := range stats.ByModel {
					middleware.RecordCacheSizeByModel(ms.Model, float64(ms.Count))
				}
			case <-appCtx.Done():
				return
			}
		}
	}()

	go func() {
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				deleted, err := repos.APIKeyHashRepo.DeleteExpired(appCtx)
				if err != nil {
					slog.Warn("failed to cleanup expired hashes", "error", err)
				} else if deleted > 0 {
					slog.Info("cleaned up expired key hashes", "count", deleted)
				}
			case <-appCtx.Done():
				return
			}
		}
	}()

	go func() {
		slog.Info("starting gateway", "addr", addr)
		// Surface effective rate-limit settings so a config file picked up from
		// an unexpected location can't enable limits silently (429 incident).
		slog.Info("rate limit config",
			"rpm", cfg.RateLimit.RPM,
			"tpm", cfg.RateLimit.TPM,
			"tpm_reservation", cfg.RateLimit.Reservation,
			"fail_closed", cfg.RateLimit.FailClosed)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("failed to start server", "error", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	slog.Info("shutting down server...", "active_requests", dm.ActiveCount())

	// Phase 1: Drain in-flight gateway streams (server.drain_timeout; the
	// SUM of all three phase budgets must fit the container stop grace).
	drainTimeout := cfg.Server.DrainTimeout
	if drainTimeout <= 0 {
		drainTimeout = 60 * time.Second
	}
	remaining := dm.Drain(drainTimeout)
	if remaining > 0 {
		slog.Warn("drain timeout exceeded, forcing shutdown", "remaining", remaining)
	} else {
		slog.Info("all in-flight requests completed during drain")
	}

	// Phase 2: Stop accepting new connections, wait for remaining
	shutdownBudget := cfg.Server.ShutdownTimeout
	if shutdownBudget <= 0 {
		shutdownBudget = 10 * time.Second
	}
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownBudget)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("server forced to shutdown", "error", err)
	}

	// Phase 3: Flush usage worker pool
	flushBudget := cfg.Server.WorkerFlushTimeout
	if flushBudget <= 0 {
		flushBudget = 10 * time.Second
	}
	workerCtx, workerCancel := context.WithTimeout(context.Background(), flushBudget)
	defer workerCancel()
	usageWorkers.Shutdown(workerCtx)

	// Phase 4: Cancel background goroutines
	videoTaskSvc.Close()
	appCancel()
	// Flush the buffered audit trail while the store is still open (Phase 5).
	// The wait is bounded — the stop grace is shared with the three phases above.
	if ext != nil && ext.Deps != nil && ext.Deps.AuditSvc != nil {
		flushed := make(chan struct{})
		go func() {
			ext.Deps.AuditSvc.Wait()
			close(flushed)
		}()
		select {
		case <-flushed:
		case <-time.After(15 * time.Second):
			slog.Warn("audit log flush timed out on shutdown; entries still buffered are lost")
		}
	}
	calibSvc.Stop() // flush calibration EMA state and stop its loop

	// Phase 5: Database cleanup
	if err := dia.Shutdown(db); err != nil {
		slog.Error("database shutdown error", "error", err)
	}

	slog.Info("server exited")
}

// registerAPIDocs publishes the bundled OpenAPI spec at /openapi.json when
// apidocs.enabled is on; switched off, the path is simply not routed (404).
func registerAPIDocs(r *gin.Engine, enabled bool) {
	if enabled {
		r.GET("/openapi.json", handler.OpenAPIHandler)
	}
}

// healthCheck is the readiness probe: a pod is served while its database
// answers and it is not shutting down. Draining is part of readiness for the
// sake of a rolling update or a scale-in: Kubernetes takes a terminating pod
// out of the Service asynchronously, and for the moment in between the pod
// is still sent requests — which the drain's middleware would answer 503.
// A 503 here, with the manifest's preStop pause in front of SIGTERM, makes
// that window empty instead of merely short.
func healthCheck(db *gorm.DB, draining *DrainingManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		if draining != nil && draining.IsDraining() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "draining"})
			return
		}
		sqlDB, err := db.DB()
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "error"})
			return
		}
		if err := sqlDB.Ping(); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "error"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

func RegisterProvidersFromDB(cfg *config.Config, db *gorm.DB, registry *provider.Registry, secretResolver *secret.SecretResolver) {
	var providers []model.Provider

	if err := db.Where("status = 1").Find(&providers).Error; err != nil {
		slog.Error("failed to load providers", "error", err)
		return
	}

	for _, p := range providers {
		// Resolve secrets for the in-memory provider instance.
		// Runtime requests resolve again via router.Resolver — this startup
		// resolution is needed for syncRegistry (admin CRUD) and provider
		// types that store apiKey as a fallback (e.g. Anthropic).
		if secretResolver != nil {
			resolvedKey, err := secretResolver.Resolve(context.Background(), p.APIKey)
			if err != nil {
				slog.Warn("resolve provider key failed", "name", p.Name, "error", err)
				continue
			}
			p.APIKey = resolvedKey

			// Resolve extra_config sensitive fields
			if len(p.ExtraConfig) > 0 {
				var extraMap map[string]any
				if json.Unmarshal(p.ExtraConfig, &extraMap) == nil {
					if err := secretResolver.ResolveExtraConfigSecrets(context.Background(), extraMap); err != nil {
						slog.Warn("resolve extra_config failed", "name", p.Name, "error", err)
					} else {
						p.ExtraConfig, _ = json.Marshal(extraMap)
					}
				}
			}
		}

		timeout := provider.ResolveHTTPTimeout(p.ExtraConfig, 300*time.Second)
		prov, err := provider.NewFromModel(&p, timeout)
		if err != nil {
			slog.Warn("skipping unsupported provider", "name", p.Name, "adapter_type", p.AdapterType, "error", err)
			continue
		}
		// VCR recording: wrap in RecordingProvider when extra_config.record=true.
		// store=nil is fine — RecordingProvider.activeStore() reads globalFixtureStore
		// dynamically, which is set later in FullSetup.
		if provider.IsRecordEnabled(p.ExtraConfig) {
			prov = provider.NewRecordingProvider(prov, p.Name, nil)
			slog.Info("recording enabled at startup", "name", p.Name)
		}
		registry.Register(p.Name, prov)
		slog.Info("registered provider", "name", p.Name, "adapter_type", p.AdapterType)
	}
}

func InitRedis(cfg *config.RedisConfig) *redis.Client {
	rdb := redis.NewClient(&redis.Options{
		Addr:         cfg.Addr(),
		Password:     cfg.Password,
		DB:           cfg.DB,
		PoolSize:     cfg.PoolSize,
		MinIdleConns: cfg.MinIdleConns,
		DialTimeout:  3 * time.Second,
		ReadTimeout:  500 * time.Millisecond,
		WriteTimeout: 500 * time.Millisecond,
		// NO automatic command retries. go-redis v9.18.0 Options.init()
		// normalizes MaxRetries: -1 -> 0 (disabled); 0 (unset OR explicit!)
		// -> 3. A previous attempt set 0 explicitly — silently restored to
		// the default 3 retries (review catch; runs with retries enabled are
		// kept as controls). The default retries network errors for EVERY
		// command including non-idempotent budget writes (reserve EVAL /
		// INCRBYFLOAT settlements): during a Redis pause the queued first
		// attempt executes on unpause AND the retry executes again — a
		// silent double-apply that raises the counters above the ledger, a
		// residue the raise-only calibration can never remove (observed
		// r22: post-outage redis +1.019 over DB). Failed ops surface to
		// callers, which already have explicit error paths (fail-open
		// checks, warn + skip). Budget divergence must stay in the
		// under-count direction the hourly calibration heals.
		MaxRetries: -1,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		slog.Warn("redis ping failed at startup — will retry at runtime", "addr", cfg.Addr(), "error", err)
	} else {
		slog.Info("redis connected", "addr", cfg.Addr())
	}
	return rdb
}

// InitCacheRedis returns the response-cache Redis client: a dedicated
// instance when cache.redis is configured (cache keys tolerate eviction —
// allkeys-lru — while quota/budget/idempotency keys on the main instance must
// not be evicted; a separate maxmemory domain requires a separate instance,
// DB numbers share maxmemory/eviction), otherwise nil (share the main one).
func InitCacheRedis(cr *config.RedisConfig) *redis.Client {
	if cr == nil || cr.Host == "" {
		return nil
	}
	addr := fmt.Sprintf("%s:%d", cr.Host, cr.Port)
	cacheRdb := redis.NewClient(&redis.Options{
		Addr:         addr,
		Password:     cr.Password,
		DB:           cr.DB,
		PoolSize:     cr.PoolSize,
		MinIdleConns: cr.MinIdleConns,
		DialTimeout:  3 * time.Second,
		ReadTimeout:  500 * time.Millisecond,
		WriteTimeout: 500 * time.Millisecond,
	})
	cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ccancel()
	if err := cacheRdb.Ping(cctx).Err(); err != nil {
		slog.Warn("cache redis ping failed at startup — will retry at runtime", "addr", addr, "error", err)
	} else {
		slog.Info("cache redis connected (dedicated instance)", "addr", addr)
	}
	return cacheRdb
}

func ensureAdminUser(db *gorm.DB, cfg *config.AdminConfig) {
	var count int64
	db.Model(&model.User{}).Where("role_id = (SELECT id FROM roles WHERE name = ?)", model.RoleAdmin).Count(&count)
	if count > 0 {
		return
	}
	var adminRole model.Role
	if err := db.Where("name = ?", model.RoleAdmin).First(&adminRole).Error; err != nil {
		slog.Warn("admin role not found, skipping admin user seed", "error", err)
		return
	}
	user := &model.User{
		Username:            cfg.Username,
		PasswordHash:        cfg.PasswordHash,
		DisplayName:         "Administrator",
		RoleID:              adminRole.ID,
		Status:              1,
		ForcePasswordChange: true,
	}
	if err := db.Create(user).Error; err != nil {
		slog.Warn("failed to seed admin user", "error", err)
	} else {
		slog.Info("seeded default admin user", "username", cfg.Username)
	}
}

func syncAdminPermissions(db *gorm.DB) {
	var adminRole model.Role
	if err := db.Where("name = ?", model.RoleAdmin).First(&adminRole).Error; err != nil {
		return
	}
	var existingActions []string
	db.Model(&model.RolePermission{}).Where("role_id = ?", adminRole.ID).Pluck("action", &existingActions)
	existing := make(map[string]bool, len(existingActions))
	for _, a := range existingActions {
		existing[a] = true
	}
	for action := range model.ValidActions {
		if !existing[action] {
			db.Create(&model.RolePermission{RoleID: adminRole.ID, Action: action})
		}
	}
}

// sseDeadlineWrap installs the per-write response deadline (acceptance
// blocker 3). It wraps OUTSIDE the gin engine so http.ResponseController is
// built from the REAL *http.response (gin's writer boxing hides the conn's
// SetWriteDeadline). Every Write/Flush arms a fresh deadline; a consumer
// that never reads gets a write timeout error instead of parking the handler
// forever. The wrapper must keep implementing http.Flusher and
// http.Hijacker for gin's writer probe.
func sseDeadlineWrap(next http.Handler, timeout time.Duration) http.Handler {
	if timeout <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctl := http.NewResponseController(w)
		dw := &deadlineResponseWriter{ResponseWriter: w, ctl: ctl, timeout: timeout}
		next.ServeHTTP(dw, r)
	})
}

type deadlineResponseWriter struct {
	http.ResponseWriter
	ctl     *http.ResponseController
	timeout time.Duration
}

func (w *deadlineResponseWriter) Write(p []byte) (int, error) {
	// Best-effort arming: controllers over exotic writers may not support
	// deadlines; failing to arm must not break the response itself.
	_ = w.ctl.SetWriteDeadline(time.Now().Add(w.timeout))
	return w.ResponseWriter.Write(p)
}

func (w *deadlineResponseWriter) Flush() {
	_ = w.ctl.SetWriteDeadline(time.Now().Add(w.timeout))
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack delegates so websocket/upgrade paths keep working through the
// wrapper (gin probes http.Hijacker on its writer; a bare embedded interface
// would NOT satisfy that probe). Deadlines do not apply after a successful
// hijack — the conn belongs to the hijacker.
func (w *deadlineResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return hj.Hijack()
}

// Unwrap lets http.ResponseController (and middleware built on it) see
// through to the REAL connection instead of treating this wrapper as the
// terminal writer.
func (w *deadlineResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// readSystemSetting returns the system_settings value for key, "" when absent.
func readSystemSetting(db *gorm.DB, key string) string {
	var s model.SystemSetting
	if err := db.Where("system_settings.key = ?", key).First(&s).Error; err != nil {
		return ""
	}
	return s.Value
}
