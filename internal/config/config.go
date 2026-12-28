package config

import (
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Server          ServerConfig          `mapstructure:"server"`
	Database        DatabaseConfig        `mapstructure:"database"`
	Redis           RedisConfig           `mapstructure:"redis"`
	Gateway         GatewayConfig         `mapstructure:"gateway"`
	Admin           AdminConfig           `mapstructure:"admin"`
	RateLimit       RateLimitConfig       `mapstructure:"rate_limit"`
	Logging         LoggingConfig         `mapstructure:"logging"`
	Cache           CacheConfig           `mapstructure:"cache"`
	SecretManager   SecretManagerConfig   `mapstructure:"secret_manager"`
	SMTP            SMTPConfig            `mapstructure:"smtp"`
	GuardrailAlert  GuardrailAlertConfig  `mapstructure:"guardrail_alert"`
	IPBinding       IPBindingConfig       `mapstructure:"ip_binding"`
	CORS            CORSConfig            `mapstructure:"cors"`
	License         LicenseConfig         `mapstructure:"license"`
	MCP             MCPConfig             `mapstructure:"mcp"`
	Crypto          CryptoConfig          `mapstructure:"crypto"`
	DataLens        DataLensConfig        `mapstructure:"datalens"`
	Captcha         CaptchaConfig         `mapstructure:"captcha"`
	Demo            DemoConfig            `mapstructure:"demo"`
	Usage           UsageConfig           `mapstructure:"usage"`
	Guard           GuardConfig           `mapstructure:"guard"`
	Toolset         ToolsetConfig         `mapstructure:"toolset"`
	Behavior        BehaviorConfig        `mapstructure:"behavior"`
	GuardrailTuning GuardrailTuningConfig `mapstructure:"guardrail_tuning"`
	Images          ImagesConfig          `mapstructure:"images"`
	Billing         BillingConfig         `mapstructure:"billing"`
	APIDocs         APIDocsConfig         `mapstructure:"apidocs"`
}

// BillingConfig declares the deployment's single settlement currency. This is
// the INITIAL declaration only (headless installs): once a value is fixed —
// onboarding wizard or first admin write — it is persisted to system_settings
// (billing_currency, write-once) and this yaml/env field never overrides the
// stored row again.
type BillingConfig struct {
	// Currency is an ISO 4217-style code (CNY, USD, EUR, JPY, ...); "" = undecided.
	Currency string `mapstructure:"currency"`
}

// APIDocsConfig switches the unauthenticated API documentation endpoints: the
// OpenAPI spec at /openapi.json and, in commercial builds, the Swagger UI.
// Off by default since 2026-12-28 (until then on, for the deployments that
// already served them): the spec is the whole admin API contract and the
// endpoint answers anyone. Turn it on where the contract is wanted — a
// developer's own instance, an Enterprise console that needs the Swagger UI;
// an instance facing the outside keeps it off. A value that is not a boolean
// makes Load fail rather than being guessed at, and a set-but-empty variable
// leaves the default in place.
type APIDocsConfig struct {
	Enabled bool `mapstructure:"enabled"`
}

// ArtifactMode: "passthrough" (default — upstream URL verbatim) | "proxy"
// (gateway-signed relay URL /v1/images/files/{token}). ProxyTTLHours bounds
// the signature validity; 0 = 24h (matching the common upstream retention).
type ImagesConfig struct {
	ArtifactMode  string `mapstructure:"artifact_mode"`
	ProxyTTLHours int    `mapstructure:"proxy_ttl_hours"`
}

// BehaviorConfig 控制实体行为基线聚合作业（docs/plans/2026-11-19-behavior-baseline-defense.md，
// 冻结 v4.0）。M1 仅暴露开关（默认关）；作业周期冻结为小时/日轮，运行参数不开放配置。
type BehaviorConfig struct {
	Enabled bool `mapstructure:"enabled"`
}

// GuardrailTuningConfig 控制护栏自适应调参作业（docs/plans/2026-11-20-guardrail-adaptive-tuning.md，
// 规划 v1.7 D10）。开关只控制自动化（作业/评估/自动应用）；人工确认与已生效
// 乘子不受它约束（恢复原值用全局重置）。默认关。
type GuardrailTuningConfig struct {
	Enabled bool `mapstructure:"enabled"`
}

// UsageConfig sizes the async usage-logging worker pool. Tasks carry billing
// data: when the queue, the overflow allowance AND the disk spill are all
// exhausted, tasks are dropped (counted by cl_worker_tasks_dropped_total).
type UsageConfig struct {
	Workers     int `mapstructure:"workers"`      // concurrent DB writers
	QueueSize   int `mapstructure:"queue_size"`   // buffered queue depth
	OverflowCap int `mapstructure:"overflow_cap"` // extra detached tasks allowed when the queue is full
	// SpoolDir arms the disk spill fallback for billing rows the pool cannot
	// accept (outage/degradation): rows persist as JSONL and a replay loop
	// feeds them back once the pool recovers. Empty disables spooling.
	SpoolDir string `mapstructure:"spool_dir"`
	// SpoolMaxBytes caps the spill file; beyond it rows drop (counted).
	SpoolMaxBytes int64 `mapstructure:"spool_max_bytes"`
	// SpoolEmergencyMaxBytes caps the second-tier overflow WAL that takes
	// rows at the DB+WAL double-failure point (main WAL at cap/unavailable
	// AND the synchronous DB commit failed). While it holds a row the row is
	// durable-pending and replay drains it after DB recovery; a real loss
	// then requires the disk itself to fail. 0/negative disables the tier
	// (legacy r34 behavior: counted loss + integrity block). Env:
	// CL_USAGE_SPOOL_EMERGENCY_MAX_BYTES.
	SpoolEmergencyMaxBytes int64 `mapstructure:"spool_emergency_max_bytes"`
	// LossPolicy decides what happens when a billing row can be persisted
	// NOWHERE (DB write failed AND the WAL could not take it):
	//   count (legacy) — increment cl_usage_rows_lost_total, keep serving;
	//   block (DECIDED DEFAULT, 2026-10-19) — ledger-integrity-first: engage
	//     the billing-integrity block, reject NEW billable requests with 503
	//     until durability recovers. Env: CL_USAGE_LOSS_POLICY.
	LossPolicy string `mapstructure:"loss_policy"`
	// IntegrityStateFile persists an engaged integrity block across process
	// restarts (r34: a restart must not silently clear an unfixed block).
	// Empty disables persistence (in-process block only). Env:
	// CL_USAGE_INTEGRITY_STATE_FILE.
	IntegrityStateFile string `mapstructure:"integrity_state_file"`
}

// GuardConfig configures the standalone crosslink-guard service (bypass
// detection deployment, docs/design/bypass-guard-service.md). The gateway
// binary ignores this section entirely.
type GuardConfig struct {
	// Queue sizes the async detection worker pool. Tasks carry detection
	// verdicts for event persistence; when the queue and the overflow
	// allowance are both exhausted, payloads are dropped (counted by
	// cl_guard_ingest_dropped_total) — the guard must never push
	// backpressure onto the mirrored customer gateway.
	Queue GuardQueueConfig `mapstructure:"queue"`
	// TraceStore bounds the in-memory request/response pairing window
	// (request prompt kept for response-side contextual engines; TTL + cap).
	TraceStore GuardTraceStoreConfig `mapstructure:"trace_store"`
	// DetectBudgetMs bounds one synchronous detection call (context
	// deadline), mirroring guardrails_request_budget_ms.
	DetectBudgetMs int `mapstructure:"detect_budget_ms"`
	// RetentionDays is the guard_events/guard_traces cleanup horizon.
	RetentionDays int `mapstructure:"retention_days"`
	// Ingest bounds payload size and the two-level (token + org) rate limits.
	Ingest GuardIngestConfig `mapstructure:"ingest"`
}

// GuardQueueConfig sizes the guard detection worker pool.
type GuardQueueConfig struct {
	Workers     int `mapstructure:"workers"`      // concurrent detection workers
	QueueSize   int `mapstructure:"queue_size"`   // buffered queue depth
	OverflowCap int `mapstructure:"overflow_cap"` // extra detached tasks when full
}

// GuardTraceStoreConfig bounds the in-memory request/response pairing window.
type GuardTraceStoreConfig struct {
	TTLMinutes int `mapstructure:"ttl_minutes"` // pairing window before expiry
	MaxEntries int `mapstructure:"max_entries"` // LRU cap across all tenants
	// MaxTraceBytes caps the text buffered for one streamed trace. A stream
	// that outgrows it is finalized with what it holds (0 = 2 MiB).
	MaxTraceBytes int `mapstructure:"max_trace_bytes"`
}

// GuardIngestConfig bounds one ingest payload and the two-level rate limits.
type GuardIngestConfig struct {
	MaxBodyBytes int64 `mapstructure:"max_body_bytes"` // 413 beyond this cap
	TokenRPM     int   `mapstructure:"token_rpm"`      // per-ingest-token requests/minute
	OrgRPM       int   `mapstructure:"org_rpm"`        // per-org aggregate requests/minute
}

type ServerConfig struct {
	Port           int           `mapstructure:"port"`
	ReadTimeout    time.Duration `mapstructure:"read_timeout"`
	WriteTimeout   time.Duration `mapstructure:"write_timeout"`
	TrustedProxies []string      `mapstructure:"trusted_proxies"`
	// StreamMaxDuration caps the total duration of one SSE stream to the
	// upstream provider (0 = uncapped). Client disconnects always propagate
	// regardless of this value; the cap only bounds runaway streams whose
	// client stays connected. It also caps one non-streaming request's whole
	// route chain: each attempt has gateway.provider_timeout of its own, and a
	// chain of N routes could hold a request for N of them.
	StreamMaxDuration time.Duration `mapstructure:"stream_max_duration"`
	// StreamIdleTimeout closes an established SSE stream when the upstream
	// sends no bytes for this long (0 = disabled). A connected-but-silent
	// upstream otherwise pins one goroutine + one upstream connection per
	// request indefinitely. Mid-stream heartbeats (e.g. `: ping`) reset it.
	StreamIdleTimeout time.Duration `mapstructure:"stream_idle_timeout"`
	// StreamFirstFrameTimeout bounds how long a stream may take, after the
	// upstream sent its response headers, to show its first frame (0 =
	// unbounded). When it fires the route has failed and the chain moves on
	// to the next one. Off by default: an upstream that only sends its first
	// frame once it is done thinking would be cut — a silent one is still
	// ended by stream_idle_timeout.
	StreamFirstFrameTimeout time.Duration `mapstructure:"stream_first_frame_timeout"`
	// StreamKeepAliveInterval is how often a stream that is still waiting for
	// its upstream's first frame puts a comment line on the client's wire (0 =
	// never). The status and headers go out with the first frame, and a proxy
	// or load balancer in front of the gateway drops a connection that stays
	// idle that long.
	StreamKeepAliveInterval time.Duration `mapstructure:"stream_keepalive_interval"`
	// StreamWriteTimeout arms a deadline before EVERY response Write/Flush on
	// the real connection (0 = disabled). http.Server.WriteTimeout is
	// intentionally 0 (it would kill healthy long SSE streams at a fixed
	// total age); instead each individual write must complete within this
	// budget. A consumer that keeps the connection open but never reads
	// therefore surfaces as a write timeout and unwinds the handler,
	// admission slot, upstream stream and billing resources — a
	// request-context deadline cannot unblock a parked TCP write. Slow but
	// live readers are unaffected (each write completes as the socket
	// drains).
	StreamWriteTimeout time.Duration `mapstructure:"stream_write_timeout"`
	// Shutdown phase budgets. Defaults preserve the historical behavior
	// (60s stream drain + 10s http.Server shutdown + 10s usage flush). Their
	// SUM plus DB/Redis teardown bounds the container stop grace period — a
	// grace shorter than drain+shutdown+flush truncates in-flight streams and
	// loses buffered usage rows.
	DrainTimeout       time.Duration `mapstructure:"drain_timeout"`
	ShutdownTimeout    time.Duration `mapstructure:"shutdown_timeout"`
	WorkerFlushTimeout time.Duration `mapstructure:"worker_flush_timeout"`
}

type DatabaseConfig struct {
	Driver   string `mapstructure:"driver"`
	Host     string `mapstructure:"host"`
	Port     int    `mapstructure:"port"`
	User     string `mapstructure:"user"`
	Password string `mapstructure:"password"`
	DBName   string `mapstructure:"dbname"`
	SSLMode  string `mapstructure:"sslmode"`
	// Timezone pins the session timezone used for SQL date bucketing
	// (DATE(created_at)) and the day boundaries of usage statistics. Empty =
	// server process local time. IANA name, e.g. "Asia/Shanghai".
	Timezone string `mapstructure:"timezone"`
	// Pool overrides. Zero = dialect built-in defaults (60 open / 60 idle /
	// 1h lifetime / 30m idle-time). Set these when running multiple replicas
	// against a shared postgres: total steady connections = replicas x
	// MaxOpenConns, which must fit the server's max_connections with headroom
	// for admin tooling, migrations and surge capacity during rolling updates.
	MaxOpenConns    int           `mapstructure:"max_open_conns"`
	MaxIdleConns    int           `mapstructure:"max_idle_conns"`
	ConnMaxLifetime time.Duration `mapstructure:"conn_max_lifetime"`
	ConnMaxIdleTime time.Duration `mapstructure:"conn_max_idle_time"`
}

func (d DatabaseConfig) DSN() string {
	switch d.Driver {
	case "postgres", "kingbase", "kingbasees":
		return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
			d.Host, d.Port, d.User, d.Password, d.DBName, d.SSLMode)
	default:
		return ""
	}
}

func (d DatabaseConfig) DSNURL() string {
	switch d.Driver {
	case "postgres", "kingbase", "kingbasees":
		u := &url.URL{
			Scheme:   "postgres",
			User:     url.UserPassword(d.User, d.Password),
			Host:     fmt.Sprintf("%s:%d", d.Host, d.Port),
			Path:     d.DBName,
			RawQuery: "sslmode=" + d.SSLMode,
		}
		return u.String()
	default:
		return ""
	}
}

type RedisConfig struct {
	Host         string `mapstructure:"host"`
	Port         int    `mapstructure:"port"`
	Password     string `mapstructure:"password"`
	DB           int    `mapstructure:"db"`
	PoolSize     int    `mapstructure:"pool_size"`
	MinIdleConns int    `mapstructure:"min_idle_conns"`
}

func (r RedisConfig) Addr() string {
	return fmt.Sprintf("%s:%d", r.Host, r.Port)
}

type GatewayConfig struct {
	AuthKey string `mapstructure:"auth_key"`
	BaseURL string `mapstructure:"base_url"`
	// InternalAllowCIDRs permits outbound provider/MCP/video connections to
	// these restricted CIDRs (e.g. an on-prem VPC range) so self-hosted LLM
	// providers on internal addresses work. Empty (default) = block all
	// restricted ranges; cloud-metadata (169.254.x.x) and loopback stay blocked
	// unless explicitly listed. Env override: CL_GATEWAY_INTERNAL_ALLOW_CIDRS.
	InternalAllowCIDRs []string `mapstructure:"internal_allow_cidrs"`
	// InternalAllowCIDRsFromEnv reports whether the static value above came
	// from the env var (true) or the YAML file (false). Not config-bound:
	// set during Load; consumed by the B5 allowlist service to label the
	// active source ("env" vs "yaml") and compute the reset fallback.
	InternalAllowCIDRsFromEnv bool `mapstructure:"-"`
	// ConcurrencyLimit caps the number of in-flight gateway (LLM proxy)
	// requests. 0 means use the built-in default (2000). Lower it for
	// resource-constrained or public demo deployments. Env override:
	// CL_GATEWAY_CONCURRENCY_LIMIT.
	ConcurrencyLimit int `mapstructure:"concurrency_limit"`
	// KeyConcurrencyLimit and OrgConcurrencyLimit cap in-flight requests per
	// API key and per organization, so one tenant cannot hold every slot of
	// ConcurrencyLimit. 0 disables the level (the default); choose values
	// from a load test before enabling. Env overrides:
	// CL_GATEWAY_KEY_CONCURRENCY_LIMIT, CL_GATEWAY_ORG_CONCURRENCY_LIMIT.
	KeyConcurrencyLimit int `mapstructure:"key_concurrency_limit"`
	OrgConcurrencyLimit int `mapstructure:"org_concurrency_limit"`
	// ProviderTimeout bounds ONE non-streaming upstream attempt (per provider,
	// before fallback moves on). Long reasoning-model generations exceed the
	// old hardcoded 30s and failed as 502s; 0 means the built-in default.
	// Streaming is NOT affected (its caps are stream_max_duration /
	// stream_idle_timeout). Env override: CL_GATEWAY_PROVIDER_TIMEOUT.
	ProviderTimeout time.Duration `mapstructure:"provider_timeout"`
	// UpstreamProxy sends every upstream request through this proxy: an http,
	// https, socks5 or socks5h URL, with or without user:password. Empty (the
	// default) sends requests direct. Opt-in on purpose — HTTPS_PROXY,
	// HTTP_PROXY and NO_PROXY are not read, so nothing changes for a deployment
	// that has them set for other software. With a proxy, the outbound address
	// policy (internal_allow_cidrs) judges the proxy's address; an internal
	// proxy has to be admitted like any other internal address. Read at
	// startup. Env override: CL_GATEWAY_UPSTREAM_PROXY.
	UpstreamProxy string `mapstructure:"upstream_proxy"`
	// UpstreamMaxConnsPerHost caps concurrent upstream connections per host
	// per provider instance (0 = default 200). Concurrent streams beyond the
	// cap queue on the pool and inflate first-token latency; raise for
	// high-concurrency deployments or add more provider rows for the same
	// upstream (pools are per provider instance).
	UpstreamMaxConnsPerHost int `mapstructure:"upstream_max_conns_per_host"`
	// UpstreamMaxIdleConnsPerHost / UpstreamMaxIdleConns size the upstream
	// idle pool (0 = defaults 20 per host / 400 total). Released conns beyond
	// the idle cap are closed and redialed: at high stream-completion rates
	// the defaults churned ~111 closes/s (r12c/r13) — raise toward the steady
	// concurrent-stream count per upstream host. Env overrides:
	// CL_GATEWAY_UPSTREAM_MAX_IDLE_CONNS_PER_HOST / _MAX_IDLE_CONNS.
	UpstreamMaxIdleConnsPerHost int `mapstructure:"upstream_max_idle_conns_per_host"`
	UpstreamMaxIdleConns        int `mapstructure:"upstream_max_idle_conns"`
	// BudgetMarkerTTL bounds the lifetime of the F1′ per-request
	// reservation/settlement idempotency markers (resvmark/settledmark) and
	// the orphan-reaper latency: an unsettled reservation is removed once
	// its marker expires, preventing permanent over-count from crashed
	// requests. Must exceed stream_max_duration plus any replay window.
	// Env override: CL_GATEWAY_BUDGET_MARKER_TTL.
	BudgetMarkerTTL string `mapstructure:"budget_marker_ttl"`
	// BudgetReapInterval bounds how long an EXPIRED reservation may hold
	// admission headroom after its marker TTL passed: the independent reap
	// loop runs on this cadence (in addition to the hourly calibration
	// round's embedded reap). Worst-case recovery bound =
	// markerTTL + reapInterval. The loop only removes ALREADY-EXPIRED
	// markers (exactly-once across replicas), so shrinking the interval
	// never releases a live/long-stream/cross-period request — only the
	// TTL does, and it must stay >= max request lifetime + replay window.
	// Env override: CL_GATEWAY_BUDGET_REAP_INTERVAL; "0" or negative
	// disables the independent loop (legacy hourly-only reap).
	BudgetReapInterval string `mapstructure:"budget_reap_interval"`
	// BudgetMetadataStaleWindow bounds how long a last-known-good team/org
	// budget snapshot may enforce after its TTL while the metadata DB is
	// unreachable (fail-safe enforcement instead of the r61 key-only
	// bypass). Limit changes propagate within TTL+staleWindow; a COLD cache
	// during an outage rejects the request (fail-closed). Env:
	// CL_GATEWAY_BUDGET_METADATA_STALE_WINDOW.
	BudgetMetadataStaleWindow string `mapstructure:"budget_metadata_stale_window"`
	// BudgetMetadataTTL overrides the team/org metadata fresh-entry TTL
	// (default 30s, cache-side). Test rounds shorten it to move the
	// fail-safe horizon (write+2*ttl+staleWindow) ahead of other outage
	// timers (auth Redis cache = 60s) and observe the budget branch live;
	// production keeps the default. Env: CL_GATEWAY_BUDGET_METADATA_TTL.
	BudgetMetadataTTL string `mapstructure:"budget_metadata_ttl"`
	// BudgetMetadataLookupTimeout bounds the per-lookup DB round trip inside
	// team/org GetSafe (r61/r78 availability fix). On a cache miss against a
	// down/unreachable DB the request previously held its admission slot for
	// the full driver dial timeout; with this bound the SAME fallback chain
	// (fresh / stale-LKG enforcement / typed fail-closed 503) is reached in
	// bounded time. This is a latency bound only — it never widens admission
	// or bypasses budget/billing. Default 2s. Env:
	// CL_GATEWAY_BUDGET_METADATA_LOOKUP_TIMEOUT.
	BudgetMetadataLookupTimeout string `mapstructure:"budget_metadata_lookup_timeout"`
	// ResolveLookupTimeout bounds the per-lookup DB round trip inside the
	// router's uncached resolve (model-mapping query). Same rationale as the
	// budget knob: a bounded miss reaches the existing degraded negative
	// cache / typed 503 path fast instead of holding a slot for the dial
	// timeout. Default 2s. Env: CL_GATEWAY_RESOLVE_LOOKUP_TIMEOUT.
	ResolveLookupTimeout string `mapstructure:"resolve_lookup_timeout"`
	// AuthLookupTimeout bounds the cold-key DB round trips in
	// KeyService.Validate (hash lookup + once-daily last_used_at write).
	// r78e measured the unbounded form: a blackhole DB (accepts, never
	// answers) held the request until the client hung up (15s curl cap).
	// The bound surfaces as ErrAuthUnavailable -> typed 503 fail-closed;
	// latency only, never widens admission. Default 2s. Env:
	// CL_GATEWAY_AUTH_LOOKUP_TIMEOUT.
	AuthLookupTimeout string `mapstructure:"auth_lookup_timeout"`
	// ModelConfigLookupTimeout bounds the semantic-cache middleware's
	// provider_models config lookup (per-model cache TTL/disabled flags),
	// which runs BEFORE the router's bounded resolver on the non-stream
	// path. On bound the middleware keeps the default cache policy and the
	// bounded resolver still fail-closes admission. Default 2s. Env:
	// CL_GATEWAY_MODEL_CONFIG_LOOKUP_TIMEOUT.
	ModelConfigLookupTimeout string `mapstructure:"model_config_lookup_timeout"`
	// InflightBodyBudgetBytes caps the TOTAL bytes of buffered request bodies
	// across all in-flight gateway requests (0 = disabled). The concurrency
	// limit alone bounds request COUNT, not memory: 2000 slots x the 10MiB
	// body ceiling is ~19.5GiB of BodyKey buffers alone. Requests are
	// rejected (503, before buffering — known length via pre-check, unknown
	// length via per-block reservation before each allocation) once the
	// budget is exhausted.
	InflightBodyBudgetBytes int64 `mapstructure:"inflight_body_budget_bytes"`
	// InflightMultipartReserveBytes is the conservative budget reservation
	// for a multipart upload with unknown Content-Length: its handler buffers
	// the form in-process (FormFile → ParseMultipartForm, ~32MB in memory
	// plus file-part copies), so uploads participate in the body budget
	// rather than bypassing it. A known Content-Length below this cap
	// reserves the actual smaller value.
	InflightMultipartReserveBytes int64 `mapstructure:"inflight_multipart_reserve_bytes"`
}

// DemoConfig controls the optional zero-cost demo mode (public /demo try page
// backed by a mock provider + embedded demo key). Disabled by default.
type DemoConfig struct {
	Enabled bool   `mapstructure:"enabled"`
	APIKey  string `mapstructure:"api_key"` // mock-only, embedded in the /demo page
}

type AdminConfig struct {
	Username     string `mapstructure:"username"`
	Password     string `mapstructure:"password"`
	PasswordHash string `mapstructure:"-"`
	JWTSecret    string `mapstructure:"jwt_secret"`
	TokenExpiry  int    `mapstructure:"token_expiry"`
}

// CaptchaConfig configures the login CAPTCHA. The default self-hosted "slider"
// provider works in any environment; cloud providers (overlay) are selectable
// via Provider for deployments with outbound network.
type CaptchaConfig struct {
	Enabled       bool                `mapstructure:"enabled"`
	Provider      string              `mapstructure:"provider"`        // slider | turnstile | tencent | aliyun
	TrustDays     int                 `mapstructure:"trust_days"`      // device-cookie lifetime, 0 = require every login
	TrustIPMask   int                 `mapstructure:"trust_ip_mask"`   // CIDR bits bound into the trust cookie, 0 = none
	RedisFailOpen bool                `mapstructure:"redis_fail_open"` // on Redis failure, allow login (rate-limit backstop)
	Slider        CaptchaSliderConfig `mapstructure:"slider"`
}

type CaptchaSliderConfig struct {
	TolerancePx    float64 `mapstructure:"tolerance_px"`
	MinPoints      int     `mapstructure:"min_points"`
	BGWidth        int     `mapstructure:"bg_width"`
	BGHeight       int     `mapstructure:"bg_height"`
	PieceSize      int     `mapstructure:"piece_size"`
	BackgroundsDir string  `mapstructure:"backgrounds_dir"` // optional dir of real photos; empty = procedural scenes (restart to apply)
}

type RateLimitConfig struct {
	RPM         int  `mapstructure:"rpm"`
	TPM         int  `mapstructure:"tpm"`
	Reservation int  `mapstructure:"tpm_reservation"`
	FailClosed  bool `mapstructure:"fail_closed"`
}

type LoggingConfig struct {
	Level  string `mapstructure:"level"`
	Format string `mapstructure:"format"`
}

type CacheConfig struct {
	Enabled       bool          `mapstructure:"enabled"`
	DefaultTTL    time.Duration `mapstructure:"default_ttl"`
	EmbeddingsTTL time.Duration `mapstructure:"embeddings_ttl"`
	MaxBodySize   int           `mapstructure:"max_body_size"`
	// Redis optionally points the response cache at a SEPARATE Redis instance
	// from the quota/budget/idempotency one. Deployments should isolate them:
	// the cache tolerates eviction (allkeys-lru, cheap RAM), while
	// quota/budget/idempotency keys must NOT be evicted (noeviction). Sharing
	// one instance forces one eviction policy over both — either the cache
	// never evicts (RAM blowup) or limits fail open. A different DB number on
	// the same instance does NOT isolate maxmemory/eviction. nil/absent =
	// share the main redis (current behavior).
	Redis *RedisConfig `mapstructure:"redis"`
}

type SecretManagerConfig struct {
	// EncryptionKey is the master key: the deployment's configuration is where
	// it lives, never the database that holds what it encrypts. Set at install
	// time (`crosslink init` writes one), changed only by a rotation.
	EncryptionKey string `mapstructure:"encryption_key"`
	// PreviousEncryptionKey names the key the last rotation retired (left in
	// <new-key-file>.previous). Decryption only: values written before the
	// rotation, by an instance that had not reloaded yet or during the
	// rotation, and the Redis hashes a rotation could not rewrite, still open
	// with it. Set it for the restart after a rotation and remove it once
	// nothing written under that key remains.
	PreviousEncryptionKey string        `mapstructure:"previous_encryption_key"`
	CacheTTL              time.Duration `mapstructure:"cache_ttl"`
}

type SMTPConfig struct {
	Host     string `mapstructure:"host"`
	Port     int    `mapstructure:"port"`
	Username string `mapstructure:"username"`
	Password string `mapstructure:"password"`
	From     string `mapstructure:"from"`
}

type GuardrailAlertConfig struct {
	Enabled           bool `mapstructure:"enabled"`
	Concurrency       int  `mapstructure:"concurrency"`
	ContentPreview    bool `mapstructure:"content_preview"`
	ContentPreviewLen int  `mapstructure:"content_preview_len"`
}

type IPBindingConfig struct {
	NotifyCooldownSeconds int `mapstructure:"notify_cooldown_seconds"` // Pro/Enterprise; 0 = default 300
}

type CORSConfig struct {
	AllowedOrigins []string `mapstructure:"allowed_origins"`
}

type LicenseConfig struct {
	ServerURL         string        `mapstructure:"server_url" yaml:"server_url"`
	LicenseKey        string        `mapstructure:"license_key" yaml:"license_key"`
	LicenseFilePath   string        `mapstructure:"license_file" yaml:"license_file"`
	OfflineFilePath   string        `mapstructure:"offline_file" yaml:"offline_file"`
	HeartbeatEnabled  bool          `mapstructure:"heartbeat_enabled" yaml:"heartbeat_enabled"`
	HeartbeatInterval time.Duration `mapstructure:"heartbeat_interval" yaml:"heartbeat_interval"`
	NodeID            string        `mapstructure:"node_id" yaml:"node_id"`
	// Product 是激活请求携带的产品维度（gateway|guard，缺省 gateway）：
	// crosslink-guard 商业构建设 guard，激活心跳据此区分节点配额
	// （license server 侧 product_type 按产品分计）。缺省值保证网关
	// 部署与旧 license server 行为完全一致（未知字段被忽略）。
	// Env: CL_LICENSE_PRODUCT.
	Product string `mapstructure:"product" yaml:"product"`
	// NodeIDFile is the persistent node-identity file used as the
	// fingerprint seed when node_id/CL_LICENSE_FINGERPRINT are unset
	// (Docker fingerprint-drift fix, 2026-10-24). Default "data/node-id"
	// relative to the working directory — keep it on the data volume.
	// Env: CL_LICENSE_NODE_ID_FILE.
	NodeIDFile string `mapstructure:"node_id_file" yaml:"node_id_file"`
	// U-37 Ed25519 signature verification (user-authorized 2026-10-19;
	// production signing keys held by the user — this tree ships none).
	// VerifyMode off|warn|enforce, DEFAULT off (the enforcement date is the
	// user's call; do not flip unilaterally). VerifyKeys is inline key
	// material or "@<path>": JSON {kid: base64 raw key} or PEM list with
	// optional "# kid=<id>" lines. Env: CL_LICENSE_VERIFY_MODE / _ISSUER /
	// _AUDIENCE / _KEYS.
	VerifyMode     string `mapstructure:"verify_mode" yaml:"verify_mode"`
	VerifyIssuer   string `mapstructure:"verify_issuer" yaml:"verify_issuer"`
	VerifyAudience string `mapstructure:"verify_audience" yaml:"verify_audience"`
	VerifyKeys     string `mapstructure:"verify_keys" yaml:"verify_keys"`
}

type MCPConfig struct {
	Enabled             bool          `mapstructure:"enabled"`
	MaxServers          int           `mapstructure:"max_servers"`
	HealthCheckInterval time.Duration `mapstructure:"health_check_interval"`
	ToolCacheTTL        time.Duration `mapstructure:"tool_cache_ttl"`
	RequestTimeout      time.Duration `mapstructure:"request_timeout"`
	HTTPMaxIdleConns    int           `mapstructure:"http_max_idle_conns"`
	RateLimitEnabled    bool          `mapstructure:"rate_limit_enabled"`
	RateLimitDefaultRPM int           `mapstructure:"rate_limit_default_rpm"`
	LogRetentionDays    int           `mapstructure:"log_retention_days"`
	// AllowStdio enables the stdio MCP transport, which spawns LOCAL subprocesses
	// configured by MCP server admins. Disabled by default because stdio lets an
	// admin with mcp:create execute arbitrary commands on the gateway host — a
	// cross-tenant RCE risk in multi-tenant deployments. The platform owner must
	// explicitly opt in. HTTP/SSE transports are unaffected. (Commercial build.)
	AllowStdio bool `mapstructure:"allow_stdio"`
	// AllowedMethods is the JSON-RPC surface proxied to upstream MCP servers.
	// Only the tool protocol is on by default: resources/read, prompts/get and
	// friends return upstream content that the per-tool permission rules and
	// the tools/call content guardrails never covered (audit #8). A method
	// enabled here beyond the default set is still subject to the server's
	// permission rules, the content guardrail and the audit log.
	// Restart-required.
	AllowedMethods []string `mapstructure:"allowed_methods"`
}

type CryptoConfig struct {
	Mode string `mapstructure:"mode"` // "standard" (default) or "gm"
}

type DataLensConfig struct {
	Enabled   bool              `mapstructure:"enabled"`
	Retention DataLensRetention `mapstructure:"retention"`
	Agg       DataLensAggConfig `mapstructure:"aggregation"`
	FromName  string            `mapstructure:"from_name"`
	FromAddr  string            `mapstructure:"from_address"`
}

// RawLogsMinRetentionDays is the shortest retention of raw usage logs that
// is enforced (DataLensRetention.RawLogsDays).
const RawLogsMinRetentionDays = 90

type DataLensRetention struct {
	// RawLogsDays is how long the raw usage_logs rows are kept. 0 — the
	// default — keeps them for good: they are the financial audit trail, and
	// everything that reads rows instead of aggregates (the usage pages, the
	// routing statistics, the behaviour baseline, the pricing volume tiers)
	// only sees the time it covers. A value has to be 0 or at least
	// RawLogsMinRetentionDays, and only acts on a usage_logs that is
	// partitioned by month: then every month that lies entirely before the
	// retention is exported to ExportDir, checked, and dropped.
	RawLogsDays int `mapstructure:"raw_logs_days"`
	// ExportDir is where the rows of a dropped month are written first, as
	// <month partition>.copy.gz. The gateway never deletes a copy.
	ExportDir  string `mapstructure:"export_dir"`
	HourlyDays int    `mapstructure:"hourly_metrics_days"`
	DailyDays  int    `mapstructure:"daily_metrics_days"`
}

type DataLensAggConfig struct {
	Interval     string `mapstructure:"interval"`
	Lookback     string `mapstructure:"lookback"`
	BackfillDays int    `mapstructure:"backfill_days"`
}

// ToolsetConfig configures the agent toolset profile collector. Consumed by
// the commercial overlay (community builds read but ignore it — same pattern
// as SMTP / guardrail_alert).
type ToolsetConfig struct {
	Enabled       bool   `mapstructure:"enabled"`      // collection master switch (on top of license)
	Granularity   string `mapstructure:"granularity"`  // name | name_desc | full (hash+size always kept)
	DescMaxLen    int    `mapstructure:"desc_max_len"` // description truncation length
	RetentionDays int    `mapstructure:"retention_days"`
	AlertEnabled  bool   `mapstructure:"alert_enabled"` // change-alert master switch (M2; rules gate further)
}

// Validate checks that config values are within acceptable ranges.
// Returns an error describing the first invalid field found.
func (c *Config) Validate() error {
	validSSLModes := map[string]bool{"disable": true, "require": true, "verify-ca": true, "verify-full": true, "allow": true, "prefer": true}
	validLogLevels := map[string]bool{"debug": true, "info": true, "warn": true, "error": true}
	validLogFormats := map[string]bool{"json": true, "text": true}

	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return fmt.Errorf("server.port must be between 1 and 65535, got %d", c.Server.Port)
	}
	if raw := strings.TrimSpace(c.Gateway.UpstreamProxy); raw != "" {
		// Checked here so a typo is a startup error, not upstream requests
		// failing one by one.
		u, err := url.Parse(raw)
		switch {
		case err != nil:
			return fmt.Errorf("gateway.upstream_proxy is not a URL: %v", err)
		case (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") || u.Host == "":
			return fmt.Errorf("gateway.upstream_proxy must be an http, https or socks5 URL, got %q", raw)
		}
	}
	switch c.Database.Driver {
	case "", "postgres":
		c.Database.Driver = "postgres"
		if c.Database.Port == 0 {
			c.Database.Port = 5432
		}
		if c.Database.Port < 1 || c.Database.Port > 65535 {
			return fmt.Errorf("database.port must be between 1 and 65535, got %d", c.Database.Port)
		}
		if c.Database.Host == "" {
			return fmt.Errorf("database.host is required for postgres")
		}
		if c.Database.DBName == "" {
			return fmt.Errorf("database.dbname is required for postgres")
		}
		if c.Database.SSLMode != "" && !validSSLModes[c.Database.SSLMode] {
			return fmt.Errorf("database.sslmode invalid: %q", c.Database.SSLMode)
		}
	case "kingbase", "kingbasees":
		c.Database.Driver = "kingbasees"
		if c.Database.Port == 0 {
			c.Database.Port = 54321
		}
		if c.Database.Port < 1 || c.Database.Port > 65535 {
			return fmt.Errorf("database.port must be between 1 and 65535, got %d", c.Database.Port)
		}
		if c.Database.Host == "" {
			return fmt.Errorf("database.host is required for kingbasees")
		}
		if c.Database.DBName == "" {
			return fmt.Errorf("database.dbname is required for kingbasees")
		}
		if c.Database.SSLMode != "" && !validSSLModes[c.Database.SSLMode] {
			return fmt.Errorf("database.sslmode invalid: %q", c.Database.SSLMode)
		}
	case "mysql", "oceanbase", "sqlite":
		return fmt.Errorf("database.driver %q is no longer supported: CrossLink runs on PostgreSQL only (docs/adr/005-postgresql-only-database.md)", c.Database.Driver)
	default:
		return fmt.Errorf("database.driver must be postgres or kingbasees, got %q", c.Database.Driver)
	}
	if c.Redis.Port < 1 || c.Redis.Port > 65535 {
		return fmt.Errorf("redis.port must be between 1 and 65535, got %d", c.Redis.Port)
	}
	if c.Redis.DB < 0 || c.Redis.DB > 15 {
		return fmt.Errorf("redis.db must be between 0 and 15, got %d", c.Redis.DB)
	}
	if c.RateLimit.RPM < 0 {
		return fmt.Errorf("rate_limit.rpm must be >= 0, got %d", c.RateLimit.RPM)
	}
	if c.RateLimit.TPM < 0 {
		return fmt.Errorf("rate_limit.tpm must be >= 0, got %d", c.RateLimit.TPM)
	}
	if c.Cache.DefaultTTL < 0 {
		return fmt.Errorf("cache.default_ttl must be >= 0, got %s", c.Cache.DefaultTTL)
	}
	if c.Admin.TokenExpiry <= 0 {
		return fmt.Errorf("admin.token_expiry must be > 0, got %d", c.Admin.TokenExpiry)
	}
	if c.Logging.Level != "" && !validLogLevels[c.Logging.Level] {
		return fmt.Errorf("logging.level invalid: %q", c.Logging.Level)
	}
	if c.Logging.Format != "" && !validLogFormats[c.Logging.Format] {
		return fmt.Errorf("logging.format invalid: %q", c.Logging.Format)
	}
	if c.Crypto.Mode != "" && c.Crypto.Mode != "standard" && c.Crypto.Mode != "gm" {
		return fmt.Errorf("crypto.mode must be 'standard' or 'gm', got: %s", c.Crypto.Mode)
	}
	// "" = not yet chosen (the wizard / first commit fixes it). Anything else
	// must be a well-formed currency code. The value is normalized (like the
	// database driver aliases above) so "eur" and "EUR" are the same choice.
	c.Billing.Currency = NormalizeCurrencyCode(c.Billing.Currency)
	if cur := c.Billing.Currency; cur != "" && !ValidCurrencyCode(cur) {
		return fmt.Errorf("billing.currency must be a 3-letter ISO 4217 currency code such as CNY, USD or EUR (or empty, to choose in the setup wizard), got: %q", cur)
	}
	if c.Crypto.Mode == "gm" && c.SecretManager.EncryptionKey != "" {
		encKey, err := base64.StdEncoding.DecodeString(c.SecretManager.EncryptionKey)
		if err != nil {
			return fmt.Errorf("GM mode: invalid encryption key (not base64): %w", err)
		}
		if len(encKey) != 16 {
			return fmt.Errorf("GM mode requires 16-byte encryption key (SM4), got %d bytes", len(encKey))
		}
	}
	// Demo mode with no api_key is NOT an error: the app generates a demo key
	// at boot when demo mode is enabled without one (persisted in
	// system_settings, shown on the public /demo page). It is a mock-only
	// public credential.
	return nil
}

func (a AdminConfig) IsDefaultJWTSecret() bool {
	return a.JWTSecret == "" || a.JWTSecret == "change-me-to-a-random-secret" || a.JWTSecret == "dev-secret-change-in-production"
}

// ExampleAdminPassword is the placeholder the example configs ship for
// admin.password; ExampleGatewayAuthKey is the root key the example config
// used to ship. Both are public values, and a config that keeps one seeds a
// credential everyone knows.
const (
	ExampleAdminPassword  = "REPLACE-WITH-A-STRONG-PASSWORD"
	ExampleGatewayAuthKey = "lgw-change-me"
)

// IsDefaultPassword reports passwords that ship in the example configs and
// public quick starts. The boot guard (and the install preflight, which
// mirrors it) refuses them: admin123 passed the single-value check while
// being baked into a published image (audit #1), and its replacement — the
// placeholder — was not added to this list either.
func (a AdminConfig) IsDefaultPassword() bool {
	return a.Password == "changeme" || a.Password == "admin123" || a.Password == ExampleAdminPassword
}

// IsDefaultAuthKey reports whether the gateway root key is the example
// value. The key is a root credential — it bypasses every API-key control —
// so a public value must not authenticate anything: the boot guard and the
// install preflight refuse it (audit #1). An empty key is fine; it disables
// the credential.
func (g GatewayConfig) IsDefaultAuthKey() bool {
	return g.AuthKey == ExampleGatewayAuthKey
}

func (a AdminConfig) IsJWTSecretInsecure() bool {
	return len(a.JWTSecret) < 32
}

// configFilePath stores the resolved config file path from Load() for later writes.
var configFilePath string

// Load reads config.yaml (if present) layered with CL_* env vars and
// validates the result. A config that fails validation is not returned.
func Load(configPath string) (*Config, error) {
	return load(configPath, true)
}

// LoadUnvalidated is Load without the final Validate step: the parsed config
// is returned even when invalid. Used by preflight, which reports every
// invalid field as its own checklist line instead of failing on the first.
// Callers that START the server must use Load.
func LoadUnvalidated(configPath string) (*Config, error) {
	return load(configPath, false)
}

func load(configPath string, validate bool) (*Config, error) {
	v := viper.New()

	v.SetConfigName("config")
	v.SetConfigType("yaml")
	if configPath != "" {
		v.AddConfigPath(configPath)
	}
	v.AddConfigPath("configs")
	v.AddConfigPath(".")

	v.SetEnvPrefix("CL")
	// Map nested config keys (e.g. "database.driver") to underscore env vars
	// (e.g. "CL_DATABASE_DRIVER"). Without this, Viper looks for a literal-dot
	// env var ("CL_DATABASE.DRIVER") which no shell can set — so every nested
	// CL_* override used by the docker-compose files silently did nothing.
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()

	// A set-but-blank CL_GATEWAY_INTERNAL_ALLOW_CIDRS or CL_SERVER_TRUSTED_PROXIES
	// would otherwise clobber the YAML value at the viper layer (AutomaticEnv
	// applies to keys that exist in the config file too); treat blank as unset
	// for this process.
	for _, name := range []string{"CL_GATEWAY_INTERNAL_ALLOW_CIDRS", "CL_SERVER_TRUSTED_PROXIES"} {
		if strings.TrimSpace(os.Getenv(name)) == "" {
			_ = os.Unsetenv(name)
		}
	}

	setDefaults(v)

	if err := v.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			return nil, fmt.Errorf("read config: %w", err)
		}
		// Config file not found is OK when env vars provide all settings
		slog.Info("no config file found, using env vars and defaults")
	} else {
		configFilePath, _ = filepath.Abs(v.ConfigFileUsed())
	}

	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("unmarshal config: %w", err)
	}
	// gateway.internal_allow_cidrs: viper cannot carry env strings into a
	// []string field, so the explicit env override is handled here. Precedence
	// matches viper's own (env > config file > default): a non-empty
	// CL_GATEWAY_INTERNAL_ALLOW_CIDRS (comma-separated CIDRs) replaces the
	// YAML value; an unset or whitespace-only env leaves the YAML value in
	// place. Entries are validated later by guardrail.SetInternalAllowlist,
	// which applies the whole list atomically or stays strict.
	// InternalAllowCIDRsFromEnv records which static layer supplied the value
	// (B5 reports the provenance and computes the reset fallback with it).
	if raw := strings.TrimSpace(os.Getenv("CL_GATEWAY_INTERNAL_ALLOW_CIDRS")); raw != "" {
		cfg.Gateway.InternalAllowCIDRs = commaList(raw)
		cfg.Gateway.InternalAllowCIDRsFromEnv = true
	}
	// server.trusted_proxies: same viper limitation, plus the key has no
	// default, so AutomaticEnv never resolves CL_SERVER_TRUSTED_PROXIES in an
	// env-only deployment — which is every offline package. The gateway then
	// trusted no proxy and saw the entry container as the client of every
	// request (login limiter and audit logs alike). Same precedence as above.
	if raw := strings.TrimSpace(os.Getenv("CL_SERVER_TRUSTED_PROXIES")); raw != "" {
		cfg.Server.TrustedProxies = commaList(raw)
	}
	if validate {
		if err := cfg.Validate(); err != nil {
			return nil, fmt.Errorf("invalid config: %w", err)
		}
	}
	return &cfg, nil
}

// commaList splits a comma-separated env value the way operators write it
// ("a, b ,"): entries are trimmed and empty ones dropped.
func commaList(raw string) []string {
	items := make([]string, 0, 4)
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			items = append(items, part)
		}
	}
	return items
}

func setDefaults(v *viper.Viper) {
	v.SetDefault("server.port", 8080)
	v.SetDefault("server.read_timeout", "30s")
	// write_timeout is intentionally NOT applied to the http.Server: a global
	// WriteTimeout kills long SSE streams mid-flight. Kept only so existing
	// YAML keeps parsing; a startup warning flags it if set.
	v.SetDefault("server.write_timeout", "0s")
	// Whole-stream and idle caps for SSE (0 = uncapped / disabled). Defaults
	// chosen defensively for production: generous enough for long reasoning
	// streams, finite enough that stalled/abandoned streams cannot pin
	// goroutines and upstream connections forever.
	v.SetDefault("server.stream_max_duration", "30m")
	v.SetDefault("server.stream_idle_timeout", "180s")
	v.SetDefault("server.stream_first_frame_timeout", "0s")
	v.SetDefault("server.stream_keepalive_interval", "10s")
	v.SetDefault("server.stream_write_timeout", "180s")
	v.SetDefault("server.drain_timeout", "60s")
	v.SetDefault("server.shutdown_timeout", "10s")
	v.SetDefault("server.worker_flush_timeout", "10s")

	v.SetDefault("usage.workers", 15)
	v.SetDefault("usage.queue_size", 1000)
	v.SetDefault("usage.overflow_cap", 200)
	v.SetDefault("usage.spool_dir", "data/usage-spool")
	v.SetDefault("usage.loss_policy", "block")
	v.SetDefault("usage.integrity_state_file", "data/billing-integrity.state")
	v.SetDefault("usage.spool_max_bytes", 100<<20)
	// Emergency overflow WAL: 1 GiB default covers a long DB outage at high
	// in-flight rates (bounded by the admission concurrency); set 0/negative
	// to disable the tier entirely.
	v.SetDefault("usage.spool_emergency_max_bytes", 1<<30)

	// crosslink-guard standalone service (docs/design/bypass-guard-service.md)
	v.SetDefault("guard.queue.workers", 8)
	v.SetDefault("guard.queue.queue_size", 1000)
	v.SetDefault("guard.queue.overflow_cap", 200)
	v.SetDefault("guard.trace_store.ttl_minutes", 15)
	v.SetDefault("guard.trace_store.max_entries", 100000)
	v.SetDefault("guard.trace_store.max_trace_bytes", 2<<20)
	v.SetDefault("guard.detect_budget_ms", 2000)
	v.SetDefault("guard.retention_days", 90)
	v.SetDefault("guard.ingest.max_body_bytes", 10<<20)
	v.SetDefault("guard.ingest.token_rpm", 600)
	v.SetDefault("guard.ingest.org_rpm", 6000)

	v.SetDefault("database.driver", "postgres")
	v.SetDefault("database.host", "localhost")
	v.SetDefault("database.port", 5432)
	v.SetDefault("database.user", "crosslink")
	v.SetDefault("database.password", "")
	v.SetDefault("database.dbname", "crosslink")
	v.SetDefault("database.sslmode", "disable")
	// Pool keys MUST have defaults or viper silently ignores their env
	// overrides (CL_DATABASE_*) — same trap as inflight_body_budget_bytes.
	// 0 keeps the dialect built-ins (60 open / 60 idle / 1h lifetime / 30m
	// idle-time).
	v.SetDefault("database.max_open_conns", 0)
	v.SetDefault("database.max_idle_conns", 0)
	v.SetDefault("database.conn_max_lifetime", 0)
	v.SetDefault("database.conn_max_idle_time", 0)
	v.SetDefault("database.timezone", "")

	v.SetDefault("redis.host", "localhost")
	v.SetDefault("redis.port", 6379)
	v.SetDefault("redis.password", "")
	v.SetDefault("redis.db", 0)
	v.SetDefault("redis.pool_size", 500)
	v.SetDefault("redis.min_idle_conns", 50)

	v.SetDefault("admin.username", "admin")
	v.SetDefault("admin.password", "changeme")
	v.SetDefault("admin.jwt_secret", "change-me-to-a-random-secret")
	v.SetDefault("admin.token_expiry", 24)

	v.SetDefault("captcha.enabled", false)
	v.SetDefault("captcha.provider", "slider")
	v.SetDefault("captcha.trust_days", 7)
	v.SetDefault("captcha.trust_ip_mask", 24)
	v.SetDefault("captcha.redis_fail_open", true)
	v.SetDefault("captcha.slider.tolerance_px", 5)
	v.SetDefault("captcha.slider.min_points", 5)
	v.SetDefault("captcha.slider.bg_width", 300)
	v.SetDefault("captcha.slider.bg_height", 150)
	v.SetDefault("captcha.slider.backgrounds_dir", "")

	v.SetDefault("gateway.concurrency_limit", 2000)
	v.SetDefault("gateway.key_concurrency_limit", 0)
	v.SetDefault("gateway.org_concurrency_limit", 0)
	v.SetDefault("gateway.provider_timeout", "180s")
	// Registered empty so CL_GATEWAY_UPSTREAM_PROXY is honored env-only.
	v.SetDefault("gateway.upstream_proxy", "")
	v.SetDefault("gateway.upstream_max_conns_per_host", 200)
	// Registered (0 = defaults 20/400) so the CL_GATEWAY_UPSTREAM_MAX_IDLE_*
	// env overrides are honored env-only — viper's AutomaticEnv only resolves
	// keys it already knows.
	v.SetDefault("gateway.upstream_max_idle_conns_per_host", 0)
	v.SetDefault("gateway.upstream_max_idle_conns", 0)
	v.SetDefault("gateway.budget_marker_ttl", "24h")
	// Registered so CL_GATEWAY_BUDGET_METADATA_STALE_WINDOW / _TTL env
	// overrides are honored env-only (viper AutomaticEnv only resolves keys
	// it knows — r70 finding: without this the env is silently inert and the
	// cache-side defaults 10m/30s run instead).
	v.SetDefault("gateway.budget_metadata_stale_window", "10m")
	v.SetDefault("gateway.budget_metadata_ttl", "30s")
	// r78 availability bounds: registered env-only keys, same rationale as
	// the two above (unregistered env is silently inert under AutomaticEnv).
	v.SetDefault("gateway.budget_metadata_lookup_timeout", "2s")
	v.SetDefault("gateway.resolve_lookup_timeout", "2s")
	// r78e follow-up bounds: the two remaining unbounded request-path DB
	// lookups (auth cold-key hash lookup; semantic-cache provider_models
	// config lookup), registered env-only keys like the two above.
	v.SetDefault("gateway.auth_lookup_timeout", "2s")
	v.SetDefault("gateway.model_config_lookup_timeout", "2s")
	// Registered so CL_GATEWAY_BUDGET_REAP_INTERVAL env-only overrides are honored
	// (template gap found by the 2026-10-22 param audit: past rounds set it via
	// yaml only; the env path was silently inert without registration).
	v.SetDefault("gateway.budget_reap_interval", "5m")
	// Registered (0 = disabled) so CL_GATEWAY_INFLIGHT_BODY_BUDGET_BYTES /
	// CL_GATEWAY_INFLIGHT_MULTIPART_RESERVE_BYTES env overrides are honored
	// env-only — viper's AutomaticEnv only resolves keys it already knows.
	v.SetDefault("gateway.inflight_body_budget_bytes", 0)
	v.SetDefault("gateway.inflight_multipart_reserve_bytes", 32<<20)
	// Empty defaults so CL_GATEWAY_AUTH_KEY / CL_ENCRYPTION_KEY env overrides
	// are honored in docker (where no config.yaml is present, AutomaticEnv only
	// resolves env for keys Viper already knows).
	v.SetDefault("gateway.auth_key", "")
	// NOTE: gateway.internal_allow_cidrs is deliberately NOT registered with
	// viper (no SetDefault/BindEnv): AutomaticEnv would then let a set-but-
	// empty env clobber the YAML value at the viper layer. The env override is
	// handled entirely in Load, which treats unset/whitespace env as "keep the
	// YAML value".
	v.SetDefault("secret_manager.encryption_key", "")
	v.SetDefault("demo.enabled", false)
	v.SetDefault("demo.api_key", "")
	v.SetDefault("captcha.slider.piece_size", 44)

	v.SetDefault("rate_limit.rpm", 0)
	v.SetDefault("rate_limit.tpm", 0)
	v.SetDefault("rate_limit.tpm_reservation", 2000)
	v.SetDefault("rate_limit.fail_closed", false)

	v.SetDefault("logging.level", "info")
	v.SetDefault("logging.format", "json")
	// Registered so CL_APIDOCS_ENABLED is honored env-only. Off by default: the
	// endpoints have no authentication (APIDocsConfig).
	v.SetDefault("apidocs.enabled", false)

	v.SetDefault("cache.enabled", true)
	v.SetDefault("cache.default_ttl", "5m")
	v.SetDefault("cache.embeddings_ttl", "60m")
	v.SetDefault("cache.max_body_size", 10485760)
	// Register the optional cache.redis block so CL_CACHE_REDIS_* env vars are
	// honored in env-only deployments (AutomaticEnv only resolves known keys).
	// Empty host (the default) means "share the main redis" — InitCacheRedis
	// treats a nil block or an empty host identically.
	v.SetDefault("cache.redis.host", "")
	v.SetDefault("cache.redis.port", 6379)
	v.SetDefault("cache.redis.password", "")
	v.SetDefault("cache.redis.db", 0)
	v.SetDefault("cache.redis.pool_size", 200)
	v.SetDefault("cache.redis.min_idle_conns", 20)

	v.SetDefault("secret_manager.cache_ttl", "5m")

	v.SetDefault("guardrail_alert.enabled", true)
	v.SetDefault("guardrail_alert.concurrency", 8)
	v.SetDefault("guardrail_alert.content_preview", true)
	v.SetDefault("guardrail_alert.content_preview_len", 200)

	v.SetDefault("license.heartbeat_enabled", false)
	v.SetDefault("license.heartbeat_interval", "24h")
	// auto (default) is FAIL-CLOSED: enforce signature verification when
	// trusted keys are configured; WITHOUT keys every licensed token is
	// rejected and the node runs as Community until keys are provisioned
	// (never accepts unverified tokens). Explicit off/warn/enforce in an
	// existing config still wins; off is a development-only escape hatch.
	v.SetDefault("license.verify_mode", "auto")
	v.SetDefault("license.verify_issuer", "")
	v.SetDefault("license.verify_audience", "")
	v.SetDefault("license.verify_keys", "")

	// U-06: viper's AutomaticEnv only resolves REGISTERED keys — these were
	// documented as env-overridable (config.example.yaml) but silently
	// ignored in pure-env deployments. Empty-string defaults keep the YAML
	// path unchanged; CL_SMTP_*/CL_LICENSE_* now actually work.
	v.SetDefault("smtp.host", "")
	v.SetDefault("smtp.port", 587)
	v.SetDefault("smtp.username", "")
	v.SetDefault("smtp.password", "")
	v.SetDefault("smtp.from", "")
	v.SetDefault("license.server_url", "")
	v.SetDefault("license.license_key", "")
	v.SetDefault("license.license_file", "")
	v.SetDefault("license.offline_file", "")
	v.SetDefault("license.node_id", "")
	// Persistent identity file (fingerprint seed when node_id is unset);
	// relative to the working directory so containers (/app) and bare metal
	// (WorkingDirectory) both land it under the data directory.
	v.SetDefault("license.node_id_file", "data/node-id")
	// Product dimension on activation requests (gateway|guard): guard
	// commercial builds set "guard" so the license server can meter node
	// quotas per product; default keeps gateway behavior byte-identical.
	v.SetDefault("license.product", "gateway")

	v.SetDefault("mcp.enabled", true)
	v.SetDefault("mcp.max_servers", 0)
	v.SetDefault("mcp.health_check_interval", "30s")
	v.SetDefault("mcp.tool_cache_ttl", "5m")
	v.SetDefault("mcp.request_timeout", "30s")
	v.SetDefault("mcp.http_max_idle_conns", 10)
	v.SetDefault("mcp.rate_limit_enabled", true)
	v.SetDefault("mcp.rate_limit_default_rpm", 60)
	v.SetDefault("mcp.log_retention_days", 180)
	// The proxied JSON-RPC surface: the tool protocol only (audit #8).
	v.SetDefault("mcp.allowed_methods", []string{"initialize", "ping", "tools/list", "tools/call"})

	v.SetDefault("crypto.mode", "standard")

	v.SetDefault("datalens.enabled", true)
	v.SetDefault("datalens.retention.raw_logs_days", 0)
	v.SetDefault("datalens.retention.export_dir", "data/usage-export")
	v.SetDefault("datalens.retention.hourly_metrics_days", 90)
	v.SetDefault("datalens.retention.daily_metrics_days", 730)
	v.SetDefault("datalens.aggregation.interval", "1h")
	v.SetDefault("datalens.aggregation.lookback", "3h")
	v.SetDefault("datalens.aggregation.backfill_days", 7)
	v.SetDefault("datalens.from_name", "CrossLink DataLens")

	v.SetDefault("toolset.enabled", true)
	v.SetDefault("toolset.granularity", "name_desc")
	v.SetDefault("toolset.desc_max_len", 200)
	v.SetDefault("toolset.retention_days", 180)
	v.SetDefault("toolset.alert_enabled", false)

	// Allow both short and long env var names for the encryption key
	v.BindEnv("secret_manager.encryption_key", "CL_ENCRYPTION_KEY", "CL_SECRET_MANAGER_ENCRYPTION_KEY")
	v.BindEnv("secret_manager.previous_encryption_key", "CL_PREVIOUS_ENCRYPTION_KEY", "CL_SECRET_MANAGER_PREVIOUS_ENCRYPTION_KEY")
	// Install-time decisions (single .env install manifest): short aliases so
	// the manifest reads CL_BILLING_CURRENCY / CL_CRYPTO_MODE instead of the
	// dotted long form. billing.currency is registered with an empty default
	// ("" = not yet chosen); viper's AutomaticEnv only resolves known keys.
	v.SetDefault("billing.currency", "")
	v.BindEnv("billing.currency", "CL_BILLING_CURRENCY")
	v.BindEnv("crypto.mode", "CL_CRYPTO_MODE")
}

// WriteLicenseKey updates the license.license_key field in the YAML config file.
// It preserves all other content in the file.
func WriteLicenseKey(key string) error {
	path := configFilePath
	if path == "" {
		path = findConfigFile()
	}
	if path == "" {
		return fmt.Errorf("config file not found")
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}

	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("parse config: %w", err)
	}

	lic, _ := raw["license"].(map[string]any)
	if lic == nil {
		lic = make(map[string]any)
	}
	lic["license_key"] = key
	raw["license"] = lic

	out, err := yaml.Marshal(raw)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}

	if err := os.WriteFile(path, out, 0600); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return nil
}

func findConfigFile() string {
	for _, p := range []string{"configs/config.yaml", "config.yaml"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}
