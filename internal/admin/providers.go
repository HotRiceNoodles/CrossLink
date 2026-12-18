package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/secret"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type ProviderHandler struct {
	repo           ProviderRepository
	modelRepo      ProviderModelRepository
	cache          CacheInvalidator
	registry       *provider.Registry
	cacheSvc       *service.CacheService
	secretResolver *secret.SecretResolver
	encStore       *secret.EncryptedDBStore
	auditSvc       *service.AuditService
	usageSvc       *service.UsageService
	latencySvc     *service.LatencyService
	fixtureStore   provider.FixtureStore   // nil = recording disabled
	health         *provider.HealthTracker // 运行时熔断视图（provider_health.go；SetHealthTracker 注入）
	// 主动探测（000141 设计 §5）：探测结果存储与设置读取器（provider_health.go；
	// SetProbeStore / SetProbeSettings 注入）。均可为 nil —— 视图回退为空数组与默认档。
	probeStore    service.ProbeStore
	probeSettings func() (enabled bool, interval int)
	// Plan pool (provider_accounts.go; SetPlanPool injects): the account rows
	// and the runtime state the account views read and the admin actions
	// reset. accountRepo nil = no pool endpoints.
	accountRepo      *repository.ProviderAccountRepo
	accountQuota     *router.AccountQuotaTracker
	accountCooldowns *router.AccountCooldownStore
	// allocRepo counts each account's directed allocations for the views
	// (SetAccountAllocations); nil = the count reads as zero.
	allocRepo *repository.ProviderAccountAllocationRepo
	// modelCRUD is the mapping repository the batch model sync upserts
	// through (SetModelCRUD); nil = the endpoint answers 503.
	modelCRUD *repository.ProviderModelCRUDRepo
	// OnModelChange is called with each model name a batch sync touched
	// (wired to the cross-instance invalidate_model broadcast); nil skips it.
	OnModelChange func(modelName string)
	// OnRegistryChange is called after a local registry mutation (create/update/delete).
	// action is "reload" or "remove"; providerName is the affected provider.
	// When nil (single-instance Community), the call is skipped.
	OnRegistryChange func(action, providerName string)
}

func NewProviderHandler(repo ProviderRepository, modelRepo ProviderModelRepository, cache CacheInvalidator, registry *provider.Registry, cacheSvc *service.CacheService, secretResolver *secret.SecretResolver, encStore *secret.EncryptedDBStore, auditSvc *service.AuditService, usageSvc *service.UsageService, latencySvc *service.LatencyService) *ProviderHandler {
	return &ProviderHandler{repo: repo, modelRepo: modelRepo, cache: cache, registry: registry, cacheSvc: cacheSvc, secretResolver: secretResolver, encStore: encStore, auditSvc: auditSvc, usageSvc: usageSvc, latencySvc: latencySvc, fixtureStore: nil}
}

// SetFixtureStore enables VCR recording. Called from app.go after construction.
func (h *ProviderHandler) SetFixtureStore(store provider.FixtureStore) { h.fixtureStore = store }

// denyNoOrgScope now lives in org_scope.go (OrgScopeGuard is the unified
// admin-surface admission; the checks below stay as handler-level defense in
// depth).

func (h *ProviderHandler) List(c *gin.Context) {
	// Audit item 2: explicit platform-scope rule — orgless Enterprise
	// non-admins get an empty list, not the global catalog.
	if denyNoOrgScope(c) {
		c.JSON(http.StatusOK, gin.H{"data": []model.Provider{}})
		return
	}
	orgID := GetOrgID(c)
	providers, err := h.repo.List(c.Request.Context(), orgID)
	if err != nil {
		internalErr(c, err, "list providers failed")
		return
	}
	for i := range providers {
		providers[i] = *redactExtraConfig(&providers[i])
	}

	// Enrich with latency data from Redis, and a plan pool with its state.
	type providerWithLatency struct {
		model.Provider
		Latency float64 `json:"latency"`
		// Plan pool (docs/design/coding-token-plan-pool.md §9.2): whether the
		// account pool is on, and how its accounts are doing right now.
		PlanMode       bool            `json:"plan_mode"`
		AccountSummary *accountSummary `json:"account_summary,omitempty"`
		// Credential rotation in progress (000140): the key a rotation
		// replaced is still standing by until this time, and the cadence
		// says when the next rotation falls due.
		PrevKeyActive  bool       `json:"prev_key_active"`
		PrevKeyUntil   *time.Time `json:"prev_key_until"`
		NextRotationAt *time.Time `json:"next_rotation_at"`
	}
	result := make([]providerWithLatency, len(providers))
	now := time.Now()
	for i := range providers {
		entry := providerWithLatency{Provider: providers[i]}
		entry.PrevKeyActive = providers[i].PrevKeyActive(now)
		entry.PrevKeyUntil = providers[i].PrevKeyUntil
		entry.NextRotationAt = providers[i].NextRotationAt()
		if h.latencySvc != nil {
			entry.Latency = h.latencySvc.GetAvgLatency(c.Request.Context(), providers[i].Name)
		}
		entry.PlanMode = provider.PlanEnabled(providers[i].ExtraConfig)
		if entry.PlanMode && h.accountRepo != nil {
			if accounts, err := h.accountRepo.ListByProvider(c.Request.Context(), providers[i].ID); err == nil {
				_, summary := h.accountViews(c.Request.Context(), &providers[i], accounts, now)
				entry.AccountSummary = &summary
			}
		}
		result[i] = entry
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

func (h *ProviderHandler) Create(c *gin.Context) {
	var input providerCreateInput
	if err := c.ShouldBindJSON(&input); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:create", "provider", "", input.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	orgID := GetOrgID(c)
	baseURL, urlMsg := validateOutboundURL("base_url", input.BaseURL)
	if urlMsg != "" {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:create", "provider", "", input.Name, service.AuditDetail(map[string]any{"reason": "provider_url_invalid"}))
		}
		errorResp(c, http.StatusBadRequest, ErrProviderURLInvalid, urlMsg)
		return
	}
	// M0/M4: validate version- and range-gated keys BEFORE the row is
	// persisted — an invalid value must fail the write, not surface as a
	// skipped provider at startup or a request-time 400 storm.
	if err := provider.ValidateCommonExtraConfig(input.AdapterType, input.ExtraConfig); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:create", "provider", "", input.Name, service.AuditDetail(map[string]any{"reason": "provider_api_version_invalid", "error": err.Error()}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	// The two 000141 labels: an unknown value is a rejected write, not a
	// silently unlabeled channel. The empty string is a valid value on create
	// (the column default) — the zero value below IS the empty label.
	if !model.ValidComputeZone(input.ComputeZone) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:create", "provider", "", input.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "compute_zone must be internal_owned, external_cloud or empty")
		return
	}
	if !model.ValidDataClassification(input.DataClassification) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:create", "provider", "", input.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "data_classification must be public, internal, confidential, secret or empty")
		return
	}

	p := &model.Provider{
		Name:        input.Name,
		DisplayName: input.DisplayName,
		AdapterType: input.AdapterType,
		BaseURL:     baseURL,
		APIKey:      input.APIKey,
		ExtraConfig: datatypes.JSON(input.ExtraConfig),
		Status:      1,

		ComputeZone:        input.ComputeZone,
		DataClassification: input.DataClassification,
	}
	if orgID != 0 {
		p.OrgID = &orgID
	}
	// A new key counts as rotated the moment it is put in (000140).
	p.Rotate(time.Now().UTC(), 0)
	if err := input.applyLifecycleTo(&p.CredentialLifecycle); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:create", "provider", "", p.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	if err := h.encryptProvider(p); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:create", "provider", "", p.Name, service.AuditDetail(map[string]any{"reason": "encrypt_failed", "error": err.Error()}))
		}
		internalErr(c, err, "encrypt provider failed")
		return
	}
	if err := h.repo.Create(c.Request.Context(), p); err != nil {
		// A name that is taken is the caller's to fix, not a fault: the same 409 the
		// onboarding wizard answers. The unique index is the check — a query first would
		// leave a window, and read differently per dialect.
		if isDuplicateNameErr(err) || errors.Is(err, gorm.ErrDuplicatedKey) {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "provider:create", "provider", "", p.Name, service.AuditDetail(map[string]any{"reason": ErrProviderExists}))
			}
			errorResp(c, http.StatusConflict, ErrProviderExists, "provider name already exists")
			return
		}
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:create", "provider", "", p.Name, service.AuditDetail(map[string]any{"reason": "internal_error", "error": err.Error()}))
		}
		internalErr(c, err, "create provider failed")
		return
	}
	applyErr := h.syncRegistry(p)
	h.cache.Invalidate()
	if h.cacheSvc != nil {
		h.cacheSvc.FlushAll(c.Request.Context())
	}
	if h.OnRegistryChange != nil {
		h.OnRegistryChange("reload", p.Name)
	}
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "provider:create", "provider", fmt.Sprintf("%d", p.ID), p.Name, service.AuditDetail(map[string]any{"after": sanitizeProviderMap(input)}))
	}
	// M0: distinguish persisted from applied — a config that saved but failed
	// to build/apply into the local registry must not masquerade as live.
	resp := gin.H{"data": providerView(p), "applied": applyErr == nil}
	if applyErr != nil {
		slog.Error("provider saved but not applied to local registry", "name", p.Name, "error", applyErr)
		resp["apply_error"] = applyErr.Error()
	}
	c.JSON(http.StatusCreated, resp)
}

func (h *ProviderHandler) Update(c *gin.Context) {
	orgID := GetOrgID(c)
	id := parseID(c.Param("id"))
	if id == 0 {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:update", "provider", c.Param("id"), "", service.AuditDetail(map[string]any{"reason": "invalid_id"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidID, "invalid id")
		return
	}
	// Audit item 2: orgless Enterprise non-admin must not resolve providers
	// through the global scope (same deny as List, object form).
	if denyNoOrgScope(c) {
		errorResp(c, http.StatusNotFound, ErrNotFound, "not found")
		return
	}
	p, err := h.repo.GetByID(c.Request.Context(), orgID, id)
	if err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:update", "provider", fmt.Sprintf("%d", id), "", service.AuditDetail(map[string]any{"reason": "not_found", "error": err.Error()}))
		}
		errorResp(c, http.StatusNotFound, ErrNotFound, "not found")
		return
	}
	before := sanitizeProviderFromModel(p)

	if sourceID, _, managed := model.ComputeManagedProvider(p.ExtraConfig); managed {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:update", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"reason": "provider_managed", "compute_source_id": sourceID}))
		}
		errorResp(c, http.StatusConflict, ErrProviderManaged, fmt.Sprintf("this channel is kept in step with compute source %d by its sync: change the source, or edit its model mappings", sourceID))
		return
	}

	var input struct {
		Name        *string         `json:"name"`
		DisplayName *string         `json:"display_name"`
		AdapterType *string         `json:"adapter_type"`
		BaseURL     *string         `json:"base_url"`
		APIKey      *string         `json:"api_key"`
		Status      *int16          `json:"status"`
		ExtraConfig json.RawMessage `json:"extra_config"`
		// The two 000141 labels: absent keeps the stored label, an explicit ""
		// clears it — plain pointers express both (unlike a time, "" here IS
		// the cleared value, so no RawMessage indirection is needed).
		ComputeZone        *string `json:"compute_zone"`
		DataClassification *string `json:"data_classification"`
		// The key's expiry and rotation cadence (000140): absent keeps the
		// stored value, null clears it.
		lifecyclePatch
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:update", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	if err := input.applyLifecycleTo(&p.CredentialLifecycle); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:update", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	// The labels are validated BEFORE any field lands on the row: a typo must
	// fail the whole write, not half-apply the patch.
	if input.ComputeZone != nil && !model.ValidComputeZone(*input.ComputeZone) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:update", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "compute_zone must be internal_owned, external_cloud or empty")
		return
	}
	if input.DataClassification != nil && !model.ValidDataClassification(*input.DataClassification) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:update", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "data_classification must be public, internal, confidential, secret or empty")
		return
	}

	// M0/M4: pre-persist validation of the incoming extra_config (same rule
	// as Create). The already-stored config stays valid unless explicitly
	// rewritten, so validating only non-nil input is sufficient here. The
	// adapter the config ends up under decides which keys apply to it.
	if input.ExtraConfig != nil {
		adapterType := p.AdapterType
		if input.AdapterType != nil {
			adapterType = *input.AdapterType
		}
		if err := provider.ValidateCommonExtraConfig(adapterType, input.ExtraConfig); err != nil {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "provider:update", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"reason": "provider_api_version_invalid", "error": err.Error()}))
			}
			errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
			return
		}
	}

	if input.Name != nil {
		p.Name = *input.Name
	}
	if input.DisplayName != nil {
		p.DisplayName = *input.DisplayName
	}
	if input.AdapterType != nil {
		p.AdapterType = *input.AdapterType
	}
	if input.BaseURL != nil {
		if *input.BaseURL != "" {
			trimmed, urlMsg := validateOutboundURL("base_url", *input.BaseURL)
			if urlMsg != "" {
				if h.auditSvc != nil {
					h.auditSvc.LogFailure(c, "provider:update", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"reason": "provider_url_invalid"}))
				}
				errorResp(c, http.StatusBadRequest, ErrProviderURLInvalid, urlMsg)
				return
			}
			p.BaseURL = trimmed
		} else {
			p.BaseURL = *input.BaseURL
		}
	}
	if input.APIKey != nil && *input.APIKey != "" {
		p.APIKey = *input.APIKey
		if p.APIKey != "" && h.encStore != nil && !secret.IsReference(p.APIKey) && !h.encStore.IsEncrypted(p.APIKey) {
			encrypted, err := h.encStore.Encrypt(p.APIKey)
			if err != nil {
				if h.auditSvc != nil {
					h.auditSvc.LogFailure(c, "provider:update", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"reason": "encrypt_failed", "error": err.Error()}))
				}
				internalErr(c, err, "encrypt api_key failed")
				return
			}
			p.APIKey = encrypted
		}
		// A direct replacement is not a rotation (000140): the new key stands
		// alone at once and any grace window of an earlier rotation ends.
		p.Rotate(time.Now().UTC(), 0)
	}
	if input.Status != nil {
		p.Status = *input.Status
	}
	if input.ComputeZone != nil {
		p.ComputeZone = *input.ComputeZone
	}
	if input.DataClassification != nil {
		p.DataClassification = *input.DataClassification
	}
	if input.ExtraConfig != nil {
		p.ExtraConfig = datatypes.JSON(input.ExtraConfig)
		if err := h.encryptExtraConfig(p); err != nil {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "provider:update", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"reason": "encrypt_failed", "error": err.Error()}))
			}
			internalErr(c, err, "encrypt extra_config failed")
			return
		}
	}

	if err := h.repo.Update(c.Request.Context(), p); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:update", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"reason": "internal_error", "error": err.Error()}))
		}
		internalErr(c, err, "update provider failed")
		return
	}
	applyErr := h.syncRegistry(p)
	h.cache.Invalidate()
	// Only flush cache if functional fields changed
	if input.BaseURL != nil || input.APIKey != nil || input.AdapterType != nil || input.Status != nil || input.ExtraConfig != nil {
		if h.cacheSvc != nil {
			h.cacheSvc.FlushAll(c.Request.Context())
		}
	}
	if h.OnRegistryChange != nil {
		h.OnRegistryChange("reload", p.Name)
	}
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "provider:update", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"before": before, "after": sanitizeProviderFromModel(p)}))
	}
	resp := gin.H{"data": providerView(p), "applied": applyErr == nil}
	if applyErr != nil {
		slog.Error("provider saved but not applied to local registry", "name", p.Name, "error", applyErr)
		resp["apply_error"] = applyErr.Error()
	}
	c.JSON(http.StatusOK, resp)
}

func (h *ProviderHandler) Delete(c *gin.Context) {
	orgID := GetOrgID(c)
	id := parseID(c.Param("id"))
	if id == 0 {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:delete", "provider", c.Param("id"), "", service.AuditDetail(map[string]any{"reason": "invalid_id"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidID, "invalid id")
		return
	}
	if denyNoOrgScope(c) { // audit item 2, object form
		errorResp(c, http.StatusNotFound, ErrNotFound, "not found")
		return
	}
	p, err := h.repo.GetByID(c.Request.Context(), orgID, id)
	if err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:delete", "provider", fmt.Sprintf("%d", id), "", service.AuditDetail(map[string]any{"reason": "not_found", "error": err.Error()}))
		}
		errorResp(c, http.StatusNotFound, ErrNotFound, "not found")
		return
	}

	// Why this channel cannot be deleted, most fundamental first: one kept in step
	// with a compute source stays refused after its mappings are gone, so it must
	// not be told to delete them first.
	if sourceID, _, managed := model.ComputeManagedProvider(p.ExtraConfig); managed {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:delete", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"reason": "provider_managed", "compute_source_id": sourceID}))
		}
		errorResp(c, http.StatusConflict, ErrProviderManaged, fmt.Sprintf("this channel is kept in step with compute source %d by its sync: remove the source instead", sourceID))
		return
	}

	count, _ := h.modelRepo.CountByProviderID(c.Request.Context(), p.ID)
	if count > 0 {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:delete", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"reason": "provider_has_models"}))
		}
		errorResp(c, http.StatusConflict, ErrProviderHasModels, fmt.Sprintf("provider still has %d model mappings, delete them first", count))
		return
	}

	// G2: providers.name carries a plain unique index, and the soft-deleted
	// row keeps occupying it — recreating under the same name would fail with
	// a phantom "already exists" pointing at a row no list shows. Rename the
	// tombstone (name + "#del#" + id) before the soft delete so the name is
	// immediately reusable. Portable across dialects; no index
	// change needed. live keeps the registered name: the registry and the
	// cross-instance remove are keyed by it, not by the tombstone.
	live := *p
	p.Name = fmt.Sprintf("%s#del#%d", p.Name, p.ID)
	if err := h.repo.Update(c.Request.Context(), p); err != nil {
		slog.Warn("provider delete: tombstone rename failed (proceeding with delete)", "id", id, "error", err)
	}

	if err := h.repo.Delete(c.Request.Context(), id); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:delete", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"reason": "internal_error", "error": err.Error()}))
		}
		internalErr(c, err, "delete provider failed")
		return
	}
	accountsDeleted := h.deletePoolAccounts(c.Request.Context(), &live)
	h.registry.Remove(live.Name)
	slog.Info("unregistered provider", "name", live.Name)
	h.cache.Invalidate()
	if h.cacheSvc != nil {
		h.cacheSvc.FlushAll(c.Request.Context())
	}
	if h.OnRegistryChange != nil {
		h.OnRegistryChange("remove", live.Name)
	}
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "provider:delete", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"before": sanitizeProviderFromModel(p), "accounts_deleted": accountsDeleted}))
	}
	c.JSON(http.StatusOK, gin.H{"message": "deleted", "accounts_deleted": accountsDeleted})
}

// syncRegistry applies a persisted provider row into the local runtime
// registry. M0: it now returns a structured error so Create/Update can tell
// the caller "saved but not applied" — a persisted config that fails to
// resolve secrets or construct must not silently masquerade as live. A
// disabled provider is an intentional removal, not an apply failure.
func (h *ProviderHandler) syncRegistry(p *model.Provider) error {
	if p.Status != 1 {
		h.registry.Remove(p.Name)
		slog.Info("unregistered provider (disabled)", "name", p.Name)
		return nil
	}
	// Work on a copy to avoid mutating the DB model
	cp := *p
	if h.secretResolver != nil {
		resolved, err := h.secretResolver.Resolve(context.Background(), cp.APIKey)
		if err != nil {
			slog.Error("syncRegistry: failed to resolve api_key", "name", p.Name, "error", err)
			return fmt.Errorf("resolve api_key: %w", err)
		}
		cp.APIKey = resolved
		if len(cp.ExtraConfig) > 0 {
			var config map[string]any
			if json.Unmarshal(cp.ExtraConfig, &config) == nil {
				if err := h.secretResolver.ResolveExtraConfigSecrets(context.Background(), config); err != nil {
					slog.Error("syncRegistry: failed to resolve extra_config secrets", "name", p.Name, "error", err)
					return fmt.Errorf("resolve extra_config secrets: %w", err)
				}
				data, err := json.Marshal(config)
				if err != nil {
					slog.Warn("marshal extra_config failed in syncRegistry", "error", err)
				}
				cp.ExtraConfig = data
			}
		}
	}
	prov, err := provider.NewFromModel(&cp, provider.ResolveHTTPTimeout(cp.ExtraConfig, 300*time.Second))
	if err != nil {
		slog.Error("failed to create provider", "name", p.Name, "adapter_type", p.AdapterType, "error", err)
		return fmt.Errorf("create provider (adapter %s): %w", p.AdapterType, err)
	}
	// VCR recording: wrap in RecordingProvider when extra_config.record=true.
	if provider.IsRecordEnabled(cp.ExtraConfig) && h.fixtureStore != nil {
		prov = provider.NewRecordingProvider(prov, p.Name, h.fixtureStore)
		slog.Info("recording enabled for provider", "name", p.Name)
	}
	h.registry.Register(p.Name, prov)
	slog.Info("synced provider to registry", "name", p.Name, "adapter_type", p.AdapterType)
	return nil
}

// ApplyDiscovered puts a provider row the platform keeps in step with something
// outside itself — a compute source's discovered endpoint — on this instance's
// registry, the same load every admin write path does, and tells the other
// instances. A disabled row is taken off instead of put on.
func (h *ProviderHandler) ApplyDiscovered(p *model.Provider) error {
	if err := h.syncRegistry(p); err != nil {
		return err
	}
	h.cache.Invalidate()
	if h.cacheSvc != nil {
		h.cacheSvc.FlushAll(context.Background())
	}
	if h.OnRegistryChange != nil {
		if p.Status == 1 {
			h.OnRegistryChange("reload", p.Name)
		} else {
			h.OnRegistryChange("remove", p.Name)
		}
	}
	return nil
}

func (h *ProviderHandler) Test(c *gin.Context) {
	orgID := GetOrgID(c)
	id := parseID(c.Param("id"))
	if id == 0 {
		errorResp(c, http.StatusBadRequest, ErrInvalidID, "invalid id")
		return
	}
	if denyNoOrgScope(c) { // audit item 2, object form
		errorResp(c, http.StatusNotFound, ErrNotFound, "not found")
		return
	}
	p, err := h.repo.GetByID(c.Request.Context(), orgID, id)
	if err != nil {
		errorResp(c, http.StatusNotFound, ErrNotFound, "not found")
		return
	}

	// Parse optional model from request body
	var input struct {
		Model     string `json:"model"`
		AccountID int64  `json:"account_id"`
	}
	c.ShouldBindJSON(&input) // intentionally ignore error — body is optional

	modelName := input.Model
	if modelName == "" {
		// Fallback: auto-pick first active model
		modelName = "test"
		if m, err := h.modelRepo.FirstByProviderID(c.Request.Context(), p.ID); err == nil {
			modelName = m.ProviderModel
		}
	}

	// Resolve secrets on a copy before constructing provider (needed for Bedrock/Vertex)
	cp, ok := h.resolvedProviderRow(c, p, gin.H{})
	if !ok {
		return
	}
	apiKey, acct := cp.APIKey, (*model.ProviderAccount)(nil)
	// A plan pool serves with its accounts' keys, not the provider row's
	// (docs/design/coding-token-plan-pool.md §9.3). account_id — query or
	// body — probes exactly that account.
	accountID := input.AccountID
	if accountID == 0 {
		accountID = parseID(c.Query("account_id"))
	}
	if h.accountRepo != nil && provider.PlanEnabled(p.ExtraConfig) {
		key, a, ok := h.poolCredentialForProbe(c, p, accountID, "provider:test", gin.H{})
		if !ok {
			return
		}
		apiKey, acct = key, a
	}
	h.runProviderProbe(c, p, &cp, apiKey, acct, modelName)
}

func (h *ProviderHandler) ListModels(c *gin.Context) {
	orgID := GetOrgID(c)
	id := parseID(c.Param("id"))
	if id == 0 {
		errorResp(c, http.StatusBadRequest, ErrInvalidID, "invalid id")
		return
	}
	if denyNoOrgScope(c) { // audit item 2, object form
		errorResp(c, http.StatusNotFound, ErrNotFound, "not found")
		return
	}
	if _, err := h.repo.GetByID(c.Request.Context(), orgID, id); err != nil {
		errorResp(c, http.StatusNotFound, ErrNotFound, "not found")
		return
	}
	models, err := h.modelRepo.ListByProviderID(c.Request.Context(), id)
	if err != nil {
		internalErr(c, err, "list provider models failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": models})
}

// ListRemoteModels enumerates the upstream catalog of a SAVED provider using the
// stored api_key resolved server-side — the stateful counterpart of the wizard's
// stateless probe (POST /providers/probe takes credentials in the body because
// at wizard time the provider does not exist yet). model.Provider.APIKey is
// json:"-" and never sent back to the frontend, so a one-click "sync models"
// on an existing provider is only possible through this endpoint; the key never
// leaves the server. No audit/usage row: read-only catalog fetch, no tokens
// billed (unlike Test, which logs a test usage row).
func (h *ProviderHandler) ListRemoteModels(c *gin.Context) {
	orgID := GetOrgID(c)
	id := parseID(c.Param("id"))
	if id == 0 {
		errorResp(c, http.StatusBadRequest, ErrInvalidID, "invalid id")
		return
	}
	if denyNoOrgScope(c) { // audit item 2, object form
		errorResp(c, http.StatusNotFound, ErrNotFound, "not found")
		return
	}
	p, err := h.repo.GetByID(c.Request.Context(), orgID, id)
	if err != nil {
		errorResp(c, http.StatusNotFound, ErrNotFound, "not found")
		return
	}

	// Resolve stored secrets on a copy before constructing the adapter (same path as Test).
	cp, ok := h.resolvedProviderRow(c, p, gin.H{"models_supported": false})
	if !ok {
		return
	}
	apiKey, acct := cp.APIKey, (*model.ProviderAccount)(nil)
	// A plan pool lists its catalog with an account's key (same rule as Test).
	if h.accountRepo != nil && provider.PlanEnabled(p.ExtraConfig) {
		key, a, ok := h.poolCredentialForProbe(c, p, parseID(c.Query("account_id")), "provider:list", gin.H{"models_supported": false})
		if !ok {
			return
		}
		apiKey, acct = key, a
	}

	prov, err := provider.NewFromModel(&cp, 15*time.Second)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "models_supported": false, "error": "unsupported provider type: " + p.AdapterType}})
		return
	}

	lister, ok := prov.(provider.ModelsLister)
	if !ok {
		// Adapter without a catalog endpoint (e.g. azure): nothing to sync, the
		// frontend falls back to manual mapping. No 1-token chat fallback here —
		// connectivity is Test's job, and a chat probe yields no catalog anyway.
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": true, "models_supported": false}})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	if policy, _ := provider.ParseUpstreamHeaderPolicy(p.ExtraConfig, accountHeadersOf(acct)); policy != nil {
		ctx = provider.ContextWithUpstreamHeaders(ctx, policy)
	}

	start := time.Now()
	models, err := lister.ListUpstreamModels(ctx, apiKey)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		slog.Error("provider remote models failed", "error", err, "provider_id", p.ID)
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "models_supported": true, "latency_ms": latency, "error": err.Error()}})
		return
	}
	out := make([]probeModel, 0, len(models))
	for _, m := range models {
		out = append(out, probeModel{ID: m.ID, OwnedBy: m.OwnedBy})
	}
	data := gin.H{
		"success":          true,
		"models_supported": true,
		"latency_ms":       latency,
		"models":           out,
	}
	if acct != nil {
		data["account"] = accountProbeView(acct)
	}
	c.JSON(http.StatusOK, gin.H{"data": data})
}

// encryptProvider encrypts plaintext api_key and extra_config sensitive fields if encryption is enabled.
func (h *ProviderHandler) encryptProvider(p *model.Provider) error {
	if h.encStore == nil {
		return nil
	}
	if p.APIKey != "" && !secret.IsReference(p.APIKey) && !h.encStore.IsEncrypted(p.APIKey) {
		encrypted, err := h.encStore.Encrypt(p.APIKey)
		if err != nil {
			return fmt.Errorf("encrypt api_key: %w", err)
		}
		p.APIKey = encrypted
	}
	return h.encryptExtraConfig(p)
}

// encryptExtraConfig encrypts sensitive fields in extra_config JSONB.
func (h *ProviderHandler) encryptExtraConfig(p *model.Provider) error {
	if h.encStore == nil {
		return nil
	}
	if len(p.ExtraConfig) == 0 {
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
		encrypted, err := h.encStore.Encrypt(strVal)
		if err != nil {
			return fmt.Errorf("encrypt extra_config field %s: %w", k, err)
		}
		config[k] = encrypted
		changed = true
	}
	if changed {
		data, err := json.Marshal(config)
		if err != nil {
			slog.Warn("marshal extra_config failed in encryptExtraConfig", "error", err)
		}
		p.ExtraConfig = data
	}
	return nil
}

// providerCreateInput is the body of POST /providers.
type providerCreateInput struct {
	Name        string          `json:"name" binding:"required"`
	DisplayName string          `json:"display_name" binding:"required"`
	AdapterType string          `json:"adapter_type" binding:"required"`
	BaseURL     string          `json:"base_url"`
	APIKey      string          `json:"api_key"`
	ExtraConfig json.RawMessage `json:"extra_config"`
	// The two 000141 labels (000141 §2.1): empty = unlabeled, the default.
	ComputeZone        string `json:"compute_zone"`
	DataClassification string `json:"data_classification"`
	// The key's expiry and rotation cadence (000140), optional.
	lifecyclePatch
}

func sanitizeProviderMap(input providerCreateInput) map[string]any {
	m := map[string]any{"name": input.Name, "display_name": input.DisplayName, "adapter_type": input.AdapterType, "base_url": input.BaseURL}
	if input.APIKey != "" {
		m["api_key_length"] = len(input.APIKey)
	}
	// The labels are plain enum values, not secrets — the audit names them so
	// "why did traffic move to owned compute" is answerable from the trail.
	m["compute_zone"] = input.ComputeZone
	m["data_classification"] = input.DataClassification
	lifecycleAudit(m, input.ExpiresAt, input.RotationPeriodDays)
	return m
}

// lifecycleAudit adds what a write said about expiry and rotation cadence to
// an audit detail. The previous key of a rotation never appears anywhere: it
// is a credential.
func lifecycleAudit(m map[string]any, expiresAt, period json.RawMessage) {
	if len(expiresAt) > 0 {
		m["expires_at"] = string(expiresAt)
	}
	if len(period) > 0 {
		m["rotation_period_days"] = string(period)
	}
}

func sanitizeProviderFromModel(p *model.Provider) map[string]any {
	return map[string]any{
		"id": p.ID, "name": p.Name, "display_name": p.DisplayName, "adapter_type": p.AdapterType,
		"base_url": p.BaseURL, "status": p.Status, "api_key_length": len(p.APIKey),
		// The two routing labels (000141) are enum values, not secrets: a
		// before/after diff shows a zone change without any credential detail.
		"compute_zone": p.ComputeZone, "data_classification": p.DataClassification,
		"expires_at": p.ExpiresAt, "rotation_period_days": p.RotationPeriodDays, "rotated_at": p.RotatedAt,
		"prev_key_active": p.PrevKeyActive(time.Now()),
	}
}

// providerView is one provider as a create / update / rotation response
// returns it: the model's own JSON (extra_config masked) plus the rotation
// state the model keeps off its JSON. The previous key itself never appears.
func providerView(p *model.Provider) gin.H {
	raw, err := json.Marshal(redactExtraConfig(p))
	if err != nil {
		return gin.H{}
	}
	var view gin.H
	if json.Unmarshal(raw, &view) != nil {
		return gin.H{}
	}
	view["next_rotation_at"] = p.NextRotationAt()
	view["prev_key_active"] = p.PrevKeyActive(time.Now())
	view["prev_key_until"] = p.PrevKeyUntil
	return view
}

// redactExtraConfig returns a copy of the Provider with sensitive extra_config fields masked.
func redactExtraConfig(p *model.Provider) *model.Provider {
	cp := *p
	if len(cp.ExtraConfig) == 0 {
		return &cp
	}
	var config map[string]any
	if json.Unmarshal(cp.ExtraConfig, &config) != nil {
		return &cp
	}
	for k := range config {
		if secret.IsSensitiveField(k) {
			config[k] = "***"
		}
	}
	data, err := json.Marshal(config)
	if err != nil {
		slog.Warn("marshal extra_config failed in redactExtraConfig", "error", err)
	}
	cp.ExtraConfig = data
	return &cp
}

func isValidProviderURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	s := strings.ToLower(u.Scheme)
	return s == "http" || s == "https"
}

func (h *ProviderHandler) ListAdapters(c *gin.Context) {
	adapters := provider.ListAdapters()
	c.JSON(http.StatusOK, gin.H{"data": adapters})
}

// logTestUsage records a successful admin test call as a "test" usage row.
// accountID is the plan-pool account whose key was used (0 = the provider's).
// attr is read by the caller before this detaches: the row is the admin's.
func (h *ProviderHandler) logTestUsage(p *model.Provider, modelName string, resp *domain.OpenAIResponse, latencyMs int64, orgID int64, accountID int64, attr service.Attribution) {
	if h.usageSvc == nil {
		return
	}
	inputTokens := 0
	outputTokens := 0
	if resp.Usage.PromptTokens > 0 {
		inputTokens = resp.Usage.PromptTokens
	}
	if resp.Usage.CompletionTokens > 0 {
		outputTokens = resp.Usage.CompletionTokens
	}
	go func() {
		defer func() { recover() }()
		bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		h.usageSvc.Log(bgCtx, attr.ApplyTo(&service.UsageEntry{
			RouteType:         "test",
			ModelRequested:    modelName,
			ModelUsed:         resp.Model,
			ProviderID:        p.ID,
			ProviderAccountID: accountID,
			OrgID:             orgID,
			InputTokens:       inputTokens,
			OutputTokens:      outputTokens,
			LatencyMs:         latencyMs,
			StatusCode:        200,
		}))
	}()
}
