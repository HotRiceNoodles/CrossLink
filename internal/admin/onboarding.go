package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/license"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/secret"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/internal/settings"
	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"log/slog"
)

// ActionAuthorizer resolves role→action permissions. *middleware.PermissionCache
// satisfies it; the indirection exists so tests can stub it without a DB.
type ActionAuthorizer interface {
	HasPermission(roleID int64, action string) bool
}

// OnboardingHandler powers the first-run wizard: a stateless upstream probe
// (Probe) and an atomic provider+models+key creator (Commit) wrapped in one
// GORM transaction so partial failures leave no rows behind.
type OnboardingHandler struct {
	db               *gorm.DB
	encStore         *secret.EncryptedDBStore
	cryptoProvider   crypto.CryptoProvider
	secretResolver   *secret.SecretResolver
	registry         *provider.Registry
	resolver         *router.Resolver
	cacheSvc         *service.CacheService
	auditSvc         *service.AuditService
	authorizer       ActionAuthorizer
	settings         *settings.Provider
	onRegistryChange func(action, providerName string)
	onModelChange    func(modelName string)
}

func NewOnboardingHandler(
	db *gorm.DB,
	encStore *secret.EncryptedDBStore,
	cp crypto.CryptoProvider,
	secretResolver *secret.SecretResolver,
	registry *provider.Registry,
	resolver *router.Resolver,
	cacheSvc *service.CacheService,
	auditSvc *service.AuditService,
) *OnboardingHandler {
	return &OnboardingHandler{
		db: db, encStore: encStore, cryptoProvider: cp,
		secretResolver: secretResolver, registry: registry,
		resolver: resolver, cacheSvc: cacheSvc, auditSvc: auditSvc,
	}
}

// SetAuthorizer wires the RBAC action checker used by Commit (audit item 1:
// the wizard is a composite creator and must gate each write by the same
// action the individual CRUD routes use). nil fails CLOSED — a handler
// without an authorizer is a wiring bug, not a license to skip checks.
func (h *OnboardingHandler) SetAuthorizer(a ActionAuthorizer) {
	h.authorizer = a
}

// authorizeAction reports whether the caller's role holds the action in the
// current tier. False on a nil authorizer (fail-closed).
func (h *OnboardingHandler) authorizeAction(roleID int64, action string) bool {
	if h.authorizer == nil {
		return false
	}
	return h.authorizer.HasPermission(roleID, action) && license.TierAllowsAction(action)
}

// SetOnRegistryChange wires the multi-instance registry-sync callback (same
// pattern as ProviderHandler.OnRegistryChange, assigned from app.go).
func (h *OnboardingHandler) SetOnRegistryChange(fn func(action, providerName string)) {
	h.onRegistryChange = fn
}

// SetOnModelChange wires the M1 model-mapping notification callback: after a
// successful wizard commit, every written model name is broadcast so other
// instances drop their resolver routes for it (targeted invalidation).
func (h *OnboardingHandler) SetOnModelChange(fn func(modelName string)) {
	h.onModelChange = fn
}

// SetSettingsProvider wires the runtime settings provider so Commit can
// hot-apply the billing_currency row it just wrote (snapshot refresh +
// process-global currency sync). nil = commit still works; the next poll tick
// picks the row up.
func (h *OnboardingHandler) SetSettingsProvider(p *settings.Provider) {
	h.settings = p
}

// ---- Probe: stateless upstream connectivity + model enumeration ----

// probeTransportTimeout bounds the probe's HTTP client at the http.Client
// level (DNS + dial + response). Package var as the test seam: on networks
// where the allowlisted-but-unreachable probe targets cannot route, every
// dial waits out the full 15s (whitespace regression alone: 6 subtests =
// 90s). Tests shorten it without changing assertion semantics — URL-policy
// admission is decided before any dial, and the dial outcome is never
// asserted.
var probeTransportTimeout = 15 * time.Second

type probeRequest struct {
	AdapterType string          `json:"adapter_type" binding:"required"`
	BaseURL     string          `json:"base_url"`
	APIKey      string          `json:"api_key"`
	ExtraConfig json.RawMessage `json:"extra_config"`
}

type probeModel struct {
	ID      string `json:"id"`
	OwnedBy string `json:"owned_by,omitempty"`
}

// Probe constructs a throwaway provider (never persisted, never logged) and,
// if the adapter supports it, enumerates upstream models. Adapters without a
// models endpoint (Azure) fall back to a 1-token chat probe that only verifies
// connectivity. Anthropic 自 2026-11-10 起实现 ModelsLister（GET /v1/models），
// probe 可正常列出其模型目录。
func (h *OnboardingHandler) Probe(c *gin.Context) {
	var input probeRequest
	if err := c.ShouldBindJSON(&input); err != nil {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	baseURL, urlMsg := validateOutboundURL("base_url", input.BaseURL)
	if urlMsg != "" {
		errorResp(c, http.StatusBadRequest, ErrProviderURLInvalid, urlMsg)
		return
	}

	tmp := &model.Provider{
		Name:        "__probe__",
		AdapterType: input.AdapterType,
		BaseURL:     baseURL,
		APIKey:      input.APIKey,
		ExtraConfig: datatypes.JSON(input.ExtraConfig),
	}
	prov, err := provider.CreateProvider(tmp, probeTransportTimeout)
	if err != nil {
		// Unsupported adapter_type or construction error → connectivity failed.
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "models_supported": false, "error": err.Error()}})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()

	if lister, ok := prov.(provider.ModelsLister); ok {
		start := time.Now()
		models, err := lister.ListUpstreamModels(ctx, input.APIKey)
		latency := time.Since(start).Milliseconds()
		if err != nil {
			c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "models_supported": true, "latency_ms": latency, "error": err.Error()}})
			return
		}
		out := make([]probeModel, 0, len(models))
		for _, m := range models {
			out = append(out, probeModel{ID: m.ID, OwnedBy: m.OwnedBy})
		}
		c.JSON(http.StatusOK, gin.H{"data": gin.H{
			"success":          true,
			"models_supported": true,
			"latency_ms":       latency,
			"models":           out,
		}})
		return
	}

	// Degraded path: no /models endpoint. Verify connectivity with a 1-token chat.
	maxTokens := 1
	req := &domain.OpenAIRequest{
		Model:     "probe",
		MaxTokens: &maxTokens,
		Messages:  []domain.OpenAIMessage{{Role: "user", Content: "hi"}},
	}
	start := time.Now()
	_, err = prov.Chat(ctx, req, input.APIKey)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "models_supported": false, "latency_ms": latency, "error": err.Error()}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"success":          true,
		"models_supported": false,
		"latency_ms":       latency,
	}})
}

// ---- Commit: atomic provider + models + key in one transaction ----

type onboardingProviderInput struct {
	Name        string          `json:"name" binding:"required"`
	DisplayName string          `json:"display_name" binding:"required"`
	AdapterType string          `json:"adapter_type" binding:"required"`
	BaseURL     string          `json:"base_url"`
	APIKey      string          `json:"api_key"`
	ExtraConfig json.RawMessage `json:"extra_config"`
	// The channel's two labels for the routing rules (000141): "" = unlabelled,
	// the same shape the create / update handlers take.
	ComputeZone        string `json:"compute_zone"`
	DataClassification string `json:"data_classification"`
}

type onboardingModelInput struct {
	ModelName     string `json:"model_name" binding:"required"`
	ProviderModel string `json:"provider_model" binding:"required"`
	// Weight omitted = onboardingModelWeight, the share of a primary mapping.
	// An explicit 0 is the fallback-only mapping it is everywhere else — but
	// the wizard sends none, and a weight-0 row sits outside every strategy's
	// primary pool (000141 walk: a channel onboarded through the wizard never
	// took part in priority / best_path ordering).
	Weight          *int    `json:"weight"`
	Priority        int     `json:"priority"`
	InputPrice      float64 `json:"input_price"`
	OutputPrice     float64 `json:"output_price"`
	RoutingStrategy string  `json:"routing_strategy"`
}

// onboardingModelWeight is the mapping weight onboarding writes when the
// caller names none — the default the console's other creation paths use.
const onboardingModelWeight = 100

type onboardingKeyInput struct {
	Name          string     `json:"name" binding:"required,max=64"`
	AllowedModels []string   `json:"allowed_models"`
	TPMLimit      int        `json:"tpm_limit"`
	RPMLimit      int        `json:"rpm_limit"`
	MaxBudget     float64    `json:"max_budget"`
	BudgetPeriod  string     `json:"budget_period"`
	ExpiresAt     *time.Time `json:"expires_at"`
}

type onboardingRequest struct {
	Provider onboardingProviderInput `json:"provider" binding:"required"`
	Models   []onboardingModelInput  `json:"models"`
	// Currency 是平台唯一结算币种（单币种设计）：首次 Commit 必填（任意 ISO 4217
	// 三位代码，如 CNY / USD / EUR / JPY），写入 system_settings.billing_currency
	// 后终身锁定；已锁定后可省略（沿用）或传相同值，传不同值则整个 Commit 被拒（409）。
	Currency string `json:"currency"`
	// Key 可选（2026-11-10）：向导只做 供应商+映射 接入——生成的密钥明文从不展示，
	// 用户拿不到却被动创建属无意义副作用；需要密钥在「API 密钥」页创建（明文只显一次可复制）。传了仍按原规则建。
	Key           *onboardingKeyInput `json:"key"`
	ReuseProvider bool                `json:"reuse_provider"` // skip provider creation if name exists, just add models (+ key)
}

// Commit creates provider + models (+ optional api key + hash) in a single transaction.
// Any failure rolls back all tables. Post-transaction side effects
// (registry sync, cache flush, audit) run best-effort and never undo the data.
func (h *OnboardingHandler) Commit(c *gin.Context) {
	var input onboardingRequest
	if err := c.ShouldBindJSON(&input); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", "", service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}

	// --- validate (reuse existing rules) ---
	if providerBaseURL, urlMsg := validateOutboundURL("base_url", input.Provider.BaseURL); urlMsg != "" {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "provider_url_invalid"}))
		}
		errorResp(c, http.StatusBadRequest, ErrProviderURLInvalid, urlMsg)
		return
	} else {
		input.Provider.BaseURL = providerBaseURL
	}
	// The same (model_name, provider_model) twice in one submission would
	// reach the unique index as one batch and come back as a 409 about the
	// provider's name. Name the pair instead, before anything is written.
	seenModels := make(map[[2]string]int, len(input.Models))
	for i, m := range input.Models {
		pair := [2]string{m.ModelName, m.ProviderModel}
		if j, dup := seenModels[pair]; dup {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "duplicate_model"}))
			}
			errorResp(c, http.StatusBadRequest, ErrInvalidRequest, fmt.Sprintf("models[%d]: duplicates models[%d] (%s / %s)", i, j, m.ModelName, m.ProviderModel))
			return
		}
		seenModels[pair] = i
	}
	for i, m := range input.Models {
		if m.InputPrice < 0 || m.OutputPrice < 0 {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "prices_negative"}))
			}
			errorResp(c, http.StatusBadRequest, ErrPricesNegative, fmt.Sprintf("models[%d]: prices must be non-negative", i))
			return
		}
		if m.Weight != nil && *m.Weight < 0 {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
			}
			errorResp(c, http.StatusBadRequest, ErrInvalidRequest, fmt.Sprintf("models[%d]: weight must be non-negative", i))
			return
		}
		strategy := m.RoutingStrategy
		if strategy == "" {
			strategy = "weighted_random"
			input.Models[i].RoutingStrategy = strategy
		}
		if !router.IsValidStrategy(router.StrategyName(strategy), nil) {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "invalid_routing_strategy"}))
			}
			errorResp(c, http.StatusBadRequest, ErrInvalidRoutingStrategy, fmt.Sprintf("models[%d]: invalid routing strategy", i))
			return
		}
	}
	if input.Key != nil {
		if input.Key.MaxBudget < 0 {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "prices_negative"}))
			}
			errorResp(c, http.StatusBadRequest, ErrPricesNegative, "key.max_budget must be non-negative")
			return
		}
		if input.Key.ExpiresAt != nil && input.Key.ExpiresAt.Before(time.Now()) {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
			}
			errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "key.expires_at must be in the future")
			return
		}
	}

	// --- billing currency: the write-once platform selection ---
	// Single-currency design: one settlement currency per deployment, fixed at
	// first install. The wizard's step-1 choice arrives here; once the
	// system_settings row exists the value is immutable for the deployment's
	// lifetime (a later Commit may omit it or repeat it, never change it).
	currencyInput := config.NormalizeCurrencyCode(input.Currency)
	if currencyInput != "" && !config.ValidCurrencyCode(currencyInput) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "currency_invalid", "currency": input.Currency}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "currency must be a 3-letter ISO 4217 code such as CNY, USD or EUR")
		return
	}
	var currencyRow model.SystemSetting
	if err := h.db.WithContext(c.Request.Context()).
		Where("system_settings.key = ?", settings.KeyBillingCurrency).
		First(&currencyRow).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			internalErr(c, err, "check billing currency failed")
			return
		}
		// Not fixed yet: the first commit MUST carry the selection — no silent
		// default on a fresh install.
		if currencyInput == "" {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "currency_required"}))
			}
			errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "billing currency must be selected on first commit (a 3-letter ISO 4217 code such as CNY, USD or EUR)")
			return
		}
	} else if settings.BillingCurrencySet(currencyRow.Value) && currencyInput != "" && currencyInput != currencyRow.Value {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name,
				service.AuditDetail(map[string]any{"reason": "currency_locked", "locked_to": currencyRow.Value, "requested": currencyInput}))
		}
		errorResp(c, http.StatusConflict, ErrBillingCurrencyLocked,
			fmt.Sprintf("billing currency is locked to %s and cannot be changed (fixed at first install)", currencyRow.Value))
		return
	}
	// Effective currency for this commit: a locked row wins; otherwise the
	// (validated, non-empty) selection about to be written.
	effectiveCurrency := currencyInput
	currencyUnset := !settings.BillingCurrencySet(currencyRow.Value)
	if !currencyUnset {
		effectiveCurrency = currencyRow.Value
	}

	orgID := GetOrgID(c)

	// Enterprise "global view" (OrgID=0) must not create resources — they would
	// be orphans belonging to no org. Community/Pro are single-tenant and rely on
	// OrgID=0 (backfilled by ensureDefaultOrganization), so only block Enterprise.
	// This is a backend backstop against any frontend hole that lets the wizard
	// open from the global view.
	if orgID == 0 && license.G().CurrentTier() == license.TierEnterprise {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest,
			"请先切换到具体企业（不要使用全局视角）再运行配置向导")
		return
	}

	// --- operation-level authorization (audit item 1 + acceptance boundary 2) ---
	// The wizard composes three writes; gate each by the same action the
	// individual CRUD routes use, checked against the ACTUAL request shape:
	// reuse skips provider:create, keyless commits skip key:create. Fail-closed
	// on a missing authorizer. This runs BEFORE the provider-existence
	// pre-check: a caller without the required actions must not learn
	// existing provider IDs/names from the structured 409.
	{
		// Same degraded posture as middleware.RequireAction (audit item 2):
		// unresolved permission data must deny this composite writer.
		if middleware.AuthPermDegraded(c) {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "auth_degraded"}))
			}
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "permission data unavailable, retry shortly", "error_code": "auth_degraded"})
			return
		}
		roleID := GetRoleID(c)
		required := make([]string, 0, 3)
		// provider:create is required whenever a NEW provider row would be
		// written: always when reuse was not requested, and after the
		// pre-check below when reuse was requested but the name is free.
		if !input.ReuseProvider {
			required = append(required, "provider:create")
		}
		if len(input.Models) > 0 {
			required = append(required, "model:create")
		}
		if input.Key != nil {
			required = append(required, "key:create")
		}
		for _, action := range required {
			if !h.authorizeAction(roleID, action) {
				if h.auditSvc != nil {
					h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "permission_denied", "action": action}))
				}
				c.JSON(http.StatusForbidden, gin.H{"error": "insufficient permissions", "error_code": "permission_denied", "action": action})
				return
			}
		}
	}

	// --- pre-check: does a provider with this name already exist? ---
	// Provider.Name has a global uniqueIndex, so the check is name-only. When
	// the caller carries an org context the lookup is org-scoped (audit item 1:
	// same rule as ProviderRepo.GetByID) so a cross-tenant name collision is
	// neither reusable nor disclosed — it surfaces later as a plain 409 from
	// the DB constraint. Platform context (orgID=0) stays global: that is the
	// Community/Pro single-tenant shape and the Enterprise platform view.
	var existingProvider model.Provider
	reuseMode := false
	{
		var found model.Provider
		q := h.db.WithContext(c.Request.Context()).Select("id", "name").Where("name = ?", input.Provider.Name)
		if orgID != 0 {
			q = q.Where("org_id = ?", orgID)
		}
		result := q.First(&found)
		if result.Error == nil {
			if !input.ReuseProvider {
				if h.auditSvc != nil {
					h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "provider_exists"}))
				}
				// Structured 409: wizard prompts the user to reuse or rename.
				// (Authorization already passed above — provider:create held.)
				c.JSON(http.StatusConflict, gin.H{
					"error":                  "provider name already exists",
					"error_code":             ErrProviderExists,
					"existing_provider_id":   found.ID,
					"existing_provider_name": found.Name,
				})
				return
			}
			existingProvider = found
			reuseMode = true
		} else if !errors.Is(result.Error, gorm.ErrRecordNotFound) {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "internal_error", "error": result.Error.Error()}))
			}
			internalErr(c, result.Error, "check existing provider failed")
			return
		}
	}

	// Reuse requested but the name is free in scope → a NEW provider row will
	// be written; provider:create is required after all (checked here, before
	// any write, and without disclosing anything — nothing was found).
	if input.ReuseProvider && !reuseMode {
		if !h.authorizeAction(GetRoleID(c), "provider:create") {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "permission_denied", "action": "provider:create"}))
			}
			c.JSON(http.StatusForbidden, gin.H{"error": "insufficient permissions", "error_code": "permission_denied", "action": "provider:create"})
			return
		}
	}

	// --- build models in memory (provider_id filled inside tx) ---
	models := make([]*model.ProviderModel, 0, len(input.Models))
	for _, m := range input.Models {
		weight := onboardingModelWeight
		if m.Weight != nil {
			weight = *m.Weight
		}
		models = append(models, &model.ProviderModel{
			ModelName:       m.ModelName,
			ProviderModel:   m.ProviderModel,
			Weight:          weight,
			Priority:        m.Priority,
			InputPrice:      m.InputPrice,
			OutputPrice:     m.OutputPrice,
			RoutingStrategy: m.RoutingStrategy,
			Status:          1,
		})
	}

	// M0/M4: pre-persist validation — an invalid api_version or timeout must
	// fail the wizard transaction, not leave a row the runtime refuses to load.
	if err := provider.ValidateCommonExtraConfig(input.Provider.AdapterType, input.Provider.ExtraConfig); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "provider_api_version_invalid", "error": err.Error()}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	// A label the wizard sends must land on the row or be refused: dropping it
	// would leave a channel the routing rules cannot see (000141 walk).
	if !model.ValidComputeZone(input.Provider.ComputeZone) || !model.ValidDataClassification(input.Provider.DataClassification) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", input.Provider.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "compute_zone must be internal_owned, external_cloud or empty; data_classification must be public, internal, confidential, secret or empty")
		return
	}

	// --- build provider (encrypt outside tx; pure CPU) ---
	p := &model.Provider{
		Name:               input.Provider.Name,
		DisplayName:        input.Provider.DisplayName,
		AdapterType:        input.Provider.AdapterType,
		BaseURL:            input.Provider.BaseURL,
		APIKey:             input.Provider.APIKey,
		ExtraConfig:        datatypes.JSON(input.Provider.ExtraConfig),
		ComputeZone:        input.Provider.ComputeZone,
		DataClassification: input.Provider.DataClassification,
		Status:             1,
	}
	if orgID != 0 {
		p.OrgID = &orgID
	}
	if !reuseMode {
		// In reuse mode the provider row already exists; don't re-encrypt/overwrite.
		if err := h.encryptProvider(p); err != nil {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", p.Name, service.AuditDetail(map[string]any{"reason": "encrypt_failed", "error": err.Error()}))
			}
			internalErr(c, err, "encrypt provider failed")
			return
		}
	} else {
		p.ID = existingProvider.ID
	}

	// --- generate key material (pure CPU, outside tx); key 是可选步骤 ---
	var rawKey, prefix string
	var key *model.APIKey
	var hashAlgo string
	if input.Key != nil {
		generated, err := service.GenerateRawKey()
		if err != nil {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", p.Name, service.AuditDetail(map[string]any{"reason": "key_generation_failed", "error": err.Error()}))
			}
			internalErr(c, err, "generate key failed")
			return
		}
		rawKey = generated
		keyHash := h.cryptoProvider.HashHex([]byte(rawKey))
		prefix = rawKey[:7]

		key = &model.APIKey{
			Name:         input.Key.Name,
			KeyHash:      keyHash,
			KeyPrefix:    prefix,
			Status:       1,
			TPMLimit:     input.Key.TPMLimit,
			RPMLimit:     input.Key.RPMLimit,
			MaxBudget:    input.Key.MaxBudget,
			BudgetPeriod: input.Key.BudgetPeriod,
			ExpiresAt:    input.Key.ExpiresAt,
		}
		if len(input.Key.AllowedModels) > 0 {
			key.AllowedModels, _ = json.Marshal(input.Key.AllowedModels)
		}
		if uid := GetUserID(c); uid > 0 {
			key.CreatedByID = &uid
		}
		if tid := GetTeamID(c); tid > 0 {
			key.TeamID = &tid
		}
		if orgID != 0 {
			key.OrgID = &orgID
		}

		hashAlgo = string(h.cryptoProvider.Algorithms().Hash)
	}

	// --- transaction: billing currency → provider → models → (+ key → hash) ---
	txErr := h.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		// Fix the settlement currency first (write-once): re-read inside the
		// transaction so a concurrent first-commit that already fixed a
		// DIFFERENT value fails this one atomically instead of silently
		// re-denominating prices committed moments earlier.
		if currencyUnset && currencyInput != "" {
			var row model.SystemSetting
			err := tx.Where("system_settings.key = ?", settings.KeyBillingCurrency).First(&row).Error
			switch {
			case err == nil:
				if row.Value != currencyInput {
					return fmt.Errorf("billing currency locked to %s by a concurrent commit", row.Value)
				}
			case errors.Is(err, gorm.ErrRecordNotFound):
				if err := tx.Save(&model.SystemSetting{
					Key: settings.KeyBillingCurrency, Value: currencyInput, UpdatedAt: time.Now().UTC(),
				}).Error; err != nil {
					return classifyCreateErr(err, "set billing currency")
				}
			default:
				return err
			}
		}
		if !reuseMode {
			if err := tx.Create(p).Error; err != nil {
				return classifyCreateErr(err, "create provider")
			}
		} else {
			// Re-read the reused provider INSIDE the transaction, scoped to the
			// caller's org (audit item 1): a provider deleted or moved between
			// the pre-check and this commit must not receive mappings, and the
			// tenant check lives in the same snapshot as the writes.
			var cnt int64
			recheck := tx.Model(&model.Provider{}).Where("id = ?", existingProvider.ID)
			if orgID != 0 {
				recheck = recheck.Where("org_id = ?", orgID)
			}
			if err := recheck.Count(&cnt).Error; err != nil {
				return classifyCreateErr(err, "recheck existing provider")
			}
			if cnt == 0 {
				return fmt.Errorf("provider no longer available for reuse")
			}
			// A label the wizard chose lands on the reused channel too; an
			// empty one leaves what the channel already carries.
			labels := map[string]any{}
			if input.Provider.ComputeZone != "" {
				labels["compute_zone"] = input.Provider.ComputeZone
			}
			if input.Provider.DataClassification != "" {
				labels["data_classification"] = input.Provider.DataClassification
			}
			if len(labels) > 0 {
				if err := tx.Model(&model.Provider{}).Where("id = ?", existingProvider.ID).Updates(labels).Error; err != nil {
					return classifyCreateErr(err, "label existing provider")
				}
			}
		}
		providerID := p.ID
		// In reuse mode, soft-dedup models: skip any model_name that already
		// exists under this provider. Single-process CLI/wizard use; the soft
		// check is sufficient and matches the import tool's behavior.
		newModels := models
		if reuseMode {
			newModels = newModels[:0]
			for _, mm := range models {
				var cnt int64
				if err := tx.Model(&model.ProviderModel{}).Where("provider_id = ? AND model_name = ?", providerID, mm.ModelName).Count(&cnt).Error; err != nil {
					return classifyCreateErr(err, "check existing model")
				}
				if cnt > 0 {
					continue // model already exists under this provider — skip
				}
				mm.ProviderID = providerID
				newModels = append(newModels, mm)
			}
			models = newModels
		} else {
			for _, mm := range models {
				mm.ProviderID = providerID
			}
		}
		if len(models) > 0 {
			if err := tx.CreateInBatches(models, 100).Error; err != nil {
				return classifyCreateErr(err, "create models")
			}
		}
		if key != nil {
			if err := tx.Create(key).Error; err != nil {
				return classifyCreateErr(err, "create api key")
			}
			hashRecord := &model.APIKeyHash{
				KeyHash:   key.KeyHash,
				KeyPrefix: prefix,
				HashAlgo:  hashAlgo,
				IsPrimary: true,
				APIKeyID:  key.ID,
			}
			if err := tx.Create(hashRecord).Error; err != nil {
				return classifyCreateErr(err, "create hash record")
			}
		}
		return nil
	})
	if txErr != nil {
		// Only the provider's own insert says anything about its name: a
		// unique violation elsewhere in the transaction (a model, the key)
		// must not offer to "reuse the provider" as if the name were taken.
		if failedStep(txErr) == "create provider" && isDuplicateNameErr(txErr) {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", p.Name, service.AuditDetail(map[string]any{"reason": "provider_exists"}))
			}
			// Race fallback: provider was inserted between pre-check and tx.
			errorResp(c, http.StatusConflict, ErrProviderExists, "provider name already exists")
			return
		}
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "onboarding:commit", "provider", "", p.Name, service.AuditDetail(map[string]any{"reason": "internal_error", "error": txErr.Error()}))
		}
		internalErr(c, txErr, txErr.Error())
		return
	}

	// --- post-commit side effects (best effort) ---
	// Hot-apply the currency row this commit may have written: swap the
	// settings snapshot (and the process-global currency) now instead of
	// waiting for the poll tick. Best-effort — the poll loop converges.
	if currencyInput != "" {
		settings.SetPlatformCurrency(effectiveCurrency)
		if h.settings != nil {
			if err := h.settings.RefreshNow(c.Request.Context()); err != nil {
				slog.Warn("onboarding: settings refresh after currency write failed; poll tick will pick it up", "error", err)
			}
		}
	}
	// Only sync the runtime registry when a NEW provider was created. In reuse
	// mode the existing provider is already registered from its original creation.
	var applyErr error
	if !reuseMode {
		applyErr = h.syncRegistry(p)
		if h.onRegistryChange != nil {
			h.onRegistryChange("reload", p.Name)
		}
	}
	if h.resolver != nil {
		h.resolver.Invalidate()
	}
	if h.cacheSvc != nil {
		h.cacheSvc.FlushAll(c.Request.Context())
	}
	// M1: broadcast the written model names so other instances drop their
	// resolver routes for exactly those models (local Invalidate above only
	// helps this node). Deduplicated — reuse mode often re-maps one name.
	if h.onModelChange != nil {
		seen := make(map[string]struct{}, len(models))
		for _, m := range models {
			if m == nil || m.ModelName == "" {
				continue
			}
			if _, dup := seen[m.ModelName]; dup {
				continue
			}
			seen[m.ModelName] = struct{}{}
			h.onModelChange(m.ModelName)
		}
	}
	if input.Key != nil && input.Key.Name != "" && OnKeyCreated != nil {
		OnKeyCreated(input.Key.Name, "", rawKey, "")
	}
	if h.auditSvc != nil {
		auditKey := ""
		if input.Key != nil {
			auditKey = input.Key.Name
		}
		h.auditSvc.LogFromContext(c, "onboarding:commit", "provider", fmt.Sprintf("%d", p.ID), p.Name, service.AuditDetail(map[string]any{
			"provider_id":      p.ID,
			"model_count":      len(models),
			"key_name":         auditKey,
			"api_key_length":   len(input.Provider.APIKey),
			"reused_provider":  reuseMode,
			"billing_currency": effectiveCurrency,
		}))
	}

	modelIDs := make([]int64, 0, len(models))
	for _, mm := range models {
		modelIDs = append(modelIDs, mm.ID)
	}
	resp := gin.H{
		"provider_id":      p.ID,
		"model_ids":        modelIDs,
		"reused_provider":  reuseMode,
		"applied":          applyErr == nil,
		"billing_currency": effectiveCurrency,
	}
	if applyErr != nil {
		slog.Error("onboarding: provider saved but not applied to local registry", "name", p.Name, "error", applyErr)
		resp["apply_error"] = applyErr.Error()
	}
	if key != nil {
		/* 明文密钥仅在建钥时返回（调用方负责展示一次）；未建钥不含该字段 */
		resp["key"] = rawKey
		resp["key_prefix"] = prefix
	}
	c.JSON(http.StatusCreated, gin.H{"data": resp})
}

// encryptProvider mirrors ProviderHandler.encryptProvider but on this handler's encStore.
func (h *OnboardingHandler) encryptProvider(p *model.Provider) error {
	if h.encStore == nil {
		return nil
	}
	if p.APIKey != "" && !secret.IsReference(p.APIKey) && !h.encStore.IsEncrypted(p.APIKey) {
		enc, err := h.encStore.Encrypt(p.APIKey)
		if err != nil {
			return fmt.Errorf("encrypt api_key: %w", err)
		}
		p.APIKey = enc
	}
	return h.encryptExtraConfig(p)
}

func (h *OnboardingHandler) encryptExtraConfig(p *model.Provider) error {
	if h.encStore == nil || len(p.ExtraConfig) == 0 {
		return nil
	}
	var config map[string]any
	if json.Unmarshal(p.ExtraConfig, &config) != nil {
		return nil
	}
	changed := false
	for k, v := range config {
		if !secret.IsSensitiveField(k) {
			continue
		}
		strVal, ok := v.(string)
		if !ok || strVal == "" || secret.IsReference(strVal) || h.encStore.IsEncrypted(strVal) {
			continue
		}
		enc, err := h.encStore.Encrypt(strVal)
		if err != nil {
			return fmt.Errorf("encrypt extra_config field %s: %w", k, err)
		}
		config[k] = enc
		changed = true
	}
	if changed {
		data, err := json.Marshal(config)
		if err != nil {
			slog.Warn("marshal extra_config failed in onboarding encrypt", "error", err)
		}
		p.ExtraConfig = data
	}
	return nil
}

// syncRegistry mirrors ProviderHandler.syncRegistry (providers.go:260).
// syncRegistry applies the committed provider row into the local registry.
// M0: returns a structured error so the wizard response can distinguish
// "saved but not applied" instead of reporting success for a provider the
// runtime refused to load.
func (h *OnboardingHandler) syncRegistry(p *model.Provider) error {
	if p.Status != 1 {
		return nil
	}
	cp := *p
	if h.secretResolver != nil {
		resolved, err := h.secretResolver.Resolve(context.Background(), cp.APIKey)
		if err != nil {
			slog.Error("onboarding syncRegistry: failed to resolve api_key", "name", p.Name, "error", err)
			return fmt.Errorf("resolve api_key: %w", err)
		}
		cp.APIKey = resolved
		if len(cp.ExtraConfig) > 0 {
			var config map[string]any
			if json.Unmarshal(cp.ExtraConfig, &config) == nil {
				if err := h.secretResolver.ResolveExtraConfigSecrets(context.Background(), config); err != nil {
					slog.Error("onboarding syncRegistry: failed to resolve extra_config secrets", "name", p.Name, "error", err)
					return fmt.Errorf("resolve extra_config secrets: %w", err)
				}
				if data, err := json.Marshal(config); err == nil {
					cp.ExtraConfig = data
				}
			}
		}
	}
	prov, err := provider.NewFromModel(&cp, provider.ResolveHTTPTimeout(cp.ExtraConfig, 300*time.Second))
	if err != nil {
		slog.Error("onboarding: failed to create provider", "name", p.Name, "adapter_type", p.AdapterType, "error", err)
		return fmt.Errorf("create provider (adapter %s): %w", p.AdapterType, err)
	}
	h.registry.Register(p.Name, prov)
	slog.Info("onboarding: synced provider to registry", "name", p.Name, "adapter_type", p.AdapterType)
	return nil
}

// wizardStepError is a failed write of the wizard's transaction, tagged with
// the step it belonged to.
type wizardStepError struct {
	step string
	err  error
}

func (e *wizardStepError) Error() string { return e.step + ": " + e.err.Error() }
func (e *wizardStepError) Unwrap() error { return e.err }

// failedStep names the wizard step err came from, or "" when it did not come
// from a tagged write.
func failedStep(err error) string {
	var se *wizardStepError
	if errors.As(err, &se) {
		return se.step
	}
	return ""
}

// classifyCreateErr annotates a GORM create error with which step failed while
// preserving the original for duplicate-name detection upstream.
func classifyCreateErr(err error, step string) error {
	return &wizardStepError{step: step, err: err}
}

// isDuplicateNameErr reports whether err is a unique-constraint violation
// (e.g. duplicate provider.Name). Matches the PostgreSQL and SQLite shapes.
func isDuplicateNameErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	// SQLSTATE 23505 (unique_violation) is locale-independent — Postgres
	// appends "(SQLSTATE 23505)" regardless of message language, so this
	// catches the zh_CN "重复键违反唯一约束" form too. The English/SQLite
	// keyword matches stay as fallbacks for other drivers.
	return strings.Contains(msg, "23505") ||
		strings.Contains(msg, "duplicate key") ||
		strings.Contains(msg, "UNIQUE constraint") ||
		strings.Contains(msg, "uniqueIndex") ||
		strings.Contains(msg, "重复键")
}
