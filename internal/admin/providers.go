package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/secret"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"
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

	// Enrich with latency data from Redis
	type providerWithLatency struct {
		model.Provider
		Latency float64 `json:"latency"`
	}
	result := make([]providerWithLatency, len(providers))
	for i, p := range providers {
		entry := providerWithLatency{Provider: p}
		if h.latencySvc != nil {
			entry.Latency = h.latencySvc.GetAvgLatency(c.Request.Context(), p.Name)
		}
		result[i] = entry
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

func (h *ProviderHandler) Create(c *gin.Context) {
	var input struct {
		Name        string          `json:"name" binding:"required"`
		DisplayName string          `json:"display_name" binding:"required"`
		AdapterType string          `json:"adapter_type" binding:"required"`
		BaseURL     string          `json:"base_url"`
		APIKey      string          `json:"api_key"`
		ExtraConfig json.RawMessage `json:"extra_config"`
	}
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

	p := &model.Provider{
		Name:        input.Name,
		DisplayName: input.DisplayName,
		AdapterType: input.AdapterType,
		BaseURL:     baseURL,
		APIKey:      input.APIKey,
		ExtraConfig: datatypes.JSON(input.ExtraConfig),
		Status:      1,
	}
	if orgID != 0 {
		p.OrgID = &orgID
	}
	if err := h.encryptProvider(p); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:create", "provider", "", p.Name, service.AuditDetail(map[string]any{"reason": "encrypt_failed", "error": err.Error()}))
		}
		internalErr(c, err, "encrypt provider failed")
		return
	}
	if err := h.repo.Create(c.Request.Context(), p); err != nil {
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
	resp := gin.H{"data": redactExtraConfig(p), "applied": applyErr == nil}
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

	var input struct {
		Name        *string         `json:"name"`
		DisplayName *string         `json:"display_name"`
		AdapterType *string         `json:"adapter_type"`
		BaseURL     *string         `json:"base_url"`
		APIKey      *string         `json:"api_key"`
		Status      *int16          `json:"status"`
		ExtraConfig json.RawMessage `json:"extra_config"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:update", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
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
	}
	if input.Status != nil {
		p.Status = *input.Status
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
	resp := gin.H{"data": redactExtraConfig(p), "applied": applyErr == nil}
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
	// immediately reusable. Portable across all three dialects; no index
	// change needed.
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
	h.registry.Remove(p.Name)
	slog.Info("unregistered provider", "name", p.Name)
	h.cache.Invalidate()
	if h.cacheSvc != nil {
		h.cacheSvc.FlushAll(c.Request.Context())
	}
	if h.OnRegistryChange != nil {
		h.OnRegistryChange("remove", p.Name)
	}
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "provider:delete", "provider", fmt.Sprintf("%d", id), p.Name, service.AuditDetail(map[string]any{"before": sanitizeProviderFromModel(p)}))
	}
	c.JSON(http.StatusOK, gin.H{"message": "deleted"})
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
		Model string `json:"model"`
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
	cp := *p
	apiKey := cp.APIKey
	if h.secretResolver != nil {
		resolved, err := h.secretResolver.Resolve(c.Request.Context(), cp.APIKey)
		if err != nil {
			c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "error": "failed to resolve api_key: " + err.Error()}})
			return
		}
		apiKey = resolved
		cp.APIKey = resolved
		if len(cp.ExtraConfig) > 0 {
			var config map[string]any
			if json.Unmarshal(cp.ExtraConfig, &config) == nil {
				if err := h.secretResolver.ResolveExtraConfigSecrets(c.Request.Context(), config); err != nil {
					c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "error": "failed to resolve extra_config: " + err.Error()}})
					return
				}
				data, err := json.Marshal(config)
				if err != nil {
					slog.Warn("marshal extra_config failed in Test", "error", err)
				}
				cp.ExtraConfig = data
			}
		}
	}

	prov, err := provider.NewFromModel(&cp, 10*time.Second)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "error": "unsupported provider type: " + p.AdapterType}})
		return
	}

	maxTokens := 1
	req := &domain.OpenAIRequest{
		Model:     modelName,
		MaxTokens: &maxTokens,
		Messages:  []domain.OpenAIMessage{{Role: "user", Content: "hi"}},
	}

	start := time.Now()
	resp, err := prov.Chat(c.Request.Context(), req, apiKey)
	latency := time.Since(start).Milliseconds()

	if err != nil {
		slog.Error("provider test failed", "error", err, "provider_id", p.ID)
		if h.auditSvc != nil {
			/* 连通失败落真实失败状态（此前 success+success:false 让失败 KPI/快速标签漏计） */
			h.auditSvc.LogFailure(c, "provider:test", "provider", fmt.Sprintf("%d", p.ID), p.Name, service.AuditDetail(map[string]any{"success": false, "model": modelName, "latency_ms": latency}))
		}
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "error": "connection failed", "latency_ms": latency}})
		return
	}

	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "provider:test", "provider", fmt.Sprintf("%d", p.ID), p.Name, service.AuditDetail(map[string]any{"success": true, "model": modelName, "latency_ms": latency}))
	}
	h.logTestUsage(p, modelName, resp, latency, orgID)
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"success":    true,
		"status":     200,
		"latency_ms": latency,
		"model":      resp.Model,
	}})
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
	cp := *p
	apiKey := cp.APIKey
	if h.secretResolver != nil {
		resolved, err := h.secretResolver.Resolve(c.Request.Context(), cp.APIKey)
		if err != nil {
			c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "models_supported": false, "error": "failed to resolve api_key: " + err.Error()}})
			return
		}
		apiKey = resolved
		cp.APIKey = resolved
		if len(cp.ExtraConfig) > 0 {
			var config map[string]any
			if json.Unmarshal(cp.ExtraConfig, &config) == nil {
				if err := h.secretResolver.ResolveExtraConfigSecrets(c.Request.Context(), config); err != nil {
					c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "models_supported": false, "error": "failed to resolve extra_config: " + err.Error()}})
					return
				}
				if data, err := json.Marshal(config); err == nil {
					cp.ExtraConfig = data
				}
			}
		}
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
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"success":          true,
		"models_supported": true,
		"latency_ms":       latency,
		"models":           out,
	}})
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
func sanitizeProviderMap(input struct {
	Name        string          `json:"name" binding:"required"`
	DisplayName string          `json:"display_name" binding:"required"`
	AdapterType string          `json:"adapter_type" binding:"required"`
	BaseURL     string          `json:"base_url"`
	APIKey      string          `json:"api_key"`
	ExtraConfig json.RawMessage `json:"extra_config"`
}) map[string]any {
	m := map[string]any{"name": input.Name, "display_name": input.DisplayName, "adapter_type": input.AdapterType, "base_url": input.BaseURL}
	if input.APIKey != "" {
		m["api_key_length"] = len(input.APIKey)
	}
	return m
}

func sanitizeProviderFromModel(p *model.Provider) map[string]any {
	return map[string]any{"id": p.ID, "name": p.Name, "display_name": p.DisplayName, "adapter_type": p.AdapterType, "base_url": p.BaseURL, "status": p.Status, "api_key_length": len(p.APIKey)}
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

func (h *ProviderHandler) logTestUsage(p *model.Provider, modelName string, resp *domain.OpenAIResponse, latencyMs int64, orgID int64) {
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
		h.usageSvc.Log(bgCtx, &service.UsageEntry{
			RouteType:      "test",
			ModelRequested: modelName,
			ModelUsed:      resp.Model,
			ProviderID:     p.ID,
			OrgID:          orgID,
			InputTokens:    inputTokens,
			OutputTokens:   outputTokens,
			LatencyMs:      latencyMs,
			StatusCode:     200,
		})
	}()
}
