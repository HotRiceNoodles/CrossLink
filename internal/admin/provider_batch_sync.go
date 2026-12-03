package admin

// Batch model sync for a plan pool (docs/design/coding-token-plan-pool.md
// §6.3, §9.2): the wizard's last step. The vendor's catalog is ticked once
// and every ticked model becomes a mapping of the provider; optionally the
// same call turns on wildcard passthrough ("*"/prefix mappings the pool
// serves without a mapping of their own).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const maxModelsPerBatchSync = 500

// SetModelCRUD injects the mapping repository the batch sync upserts through.
// Called from ProvideAdminHandlers; nil disables the endpoint (503).
func (h *ProviderHandler) SetModelCRUD(repo *repository.ProviderModelCRUDRepo) { h.modelCRUD = repo }

// batchSyncDefaults are the column defaults applied to every created mapping
// and the catalog switches applied to the provider.
type batchSyncDefaults struct {
	Weight            int      `json:"weight"`
	Priority          int      `json:"priority"`
	AllowedExtensions []string `json:"allowed_extensions"`
	UpdateCatalog     bool     `json:"update_catalog"`
	EnableWildcard    bool     `json:"enable_wildcard"`
	WildcardAllowlist []string `json:"wildcard_allowlist"`
}

type batchSyncModel struct {
	ModelName     string   `json:"model_name"`
	ProviderModel string   `json:"provider_model"`
	InputPrice    *float64 `json:"input_price"`
	OutputPrice   *float64 `json:"output_price"`
	MaxContext    *int     `json:"max_context"`
	Modality      string   `json:"modality"`
}

// BatchSyncModels POST /admin/api/providers/:id/models/batch-sync.
func (h *ProviderHandler) BatchSyncModels(c *gin.Context) {
	var in struct {
		Models   []batchSyncModel  `json:"models"`
		Defaults batchSyncDefaults `json:"defaults"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	p, ok := h.poolProvider(c)
	if !ok {
		return
	}
	if h.modelCRUD == nil {
		errorResp(c, http.StatusServiceUnavailable, "plan_pool_unavailable", "model repository not wired")
		return
	}
	orgID := GetOrgID(c)
	if len(in.Models) == 0 {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "models must contain at least one model")
		return
	}
	if len(in.Models) > maxModelsPerBatchSync {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, fmt.Sprintf("at most %d models per sync", maxModelsPerBatchSync))
		return
	}

	// Wildcard passthrough is a plan-pool feature: the resolver honors "*"/
	// prefix mappings only for a provider with wildcard_enabled, which in
	// turn requires plan_mode.
	planMode := provider.PlanEnabled(p.ExtraConfig)
	wildcard := in.Defaults.EnableWildcard
	if wildcard && !planMode {
		errorResp(c, http.StatusBadRequest, ErrWildcardRequiresPlanPool, "wildcard passthrough requires a provider with plan_mode on")
		return
	}
	for _, pattern := range in.Defaults.WildcardAllowlist {
		if !validWildcardPattern(pattern) {
			errorResp(c, http.StatusBadRequest, ErrInvalidRequest, fmt.Sprintf("wildcard_allowlist: %q is not a model name or a trailing-* pattern", pattern))
			return
		}
	}
	defaults := in.Defaults
	if defaults.Weight < 0 || defaults.Priority < 0 {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "weight and priority must not be negative")
		return
	}
	var extraConfig datatypes.JSON
	if len(defaults.AllowedExtensions) > 0 {
		raw, _ := json.Marshal(map[string]any{"allowed_extensions": defaults.AllowedExtensions})
		if err := router.ValidateModelExtensionConfig(raw); err != nil {
			errorResp(c, http.StatusBadRequest, ErrModelExtensionInvalid, err.Error())
			return
		}
		extraConfig = datatypes.JSON(raw)
	}

	ctx := c.Request.Context()
	type rowError struct {
		Model string `json:"model"`
		Error string `json:"error"`
	}
	var rowErrors []rowError
	upserted, skipped := 0, 0
	names := make([]string, 0, len(in.Models))
	seen := map[string]bool{}
	for _, m := range in.Models {
		name := strings.TrimSpace(m.ModelName)
		wild := router.IsWildcardModelName(name) || name == "*"
		switch {
		case name == "":
			rowErrors = append(rowErrors, rowError{"", "model_name is required"})
		case seen[name]:
			rowErrors = append(rowErrors, rowError{name, "duplicate in request"})
		case wild && !wildcard:
			rowErrors = append(rowErrors, rowError{name, "a wildcard model_name requires enable_wildcard"})
		case (m.InputPrice != nil && *m.InputPrice < 0) || (m.OutputPrice != nil && *m.OutputPrice < 0):
			rowErrors = append(rowErrors, rowError{name, "prices must be non-negative"})
		case m.MaxContext != nil && *m.MaxContext <= 0:
			rowErrors = append(rowErrors, rowError{name, "max_context must be a positive token count"})
		case m.Modality != "" && !model.IsValidModality(m.Modality):
			rowErrors = append(rowErrors, rowError{name, fmt.Sprintf("invalid modality %q", m.Modality)})
		default:
			seen[name] = true
			n, err := h.upsertMapping(ctx, p, orgID, name, m, defaults, extraConfig)
			if err != nil {
				rowErrors = append(rowErrors, rowError{name, err.Error()})
			} else {
				upserted += n
				names = append(names, name)
			}
		}
	}
	skipped = len(rowErrors)

	catalogUpdated := false
	if defaults.UpdateCatalog || wildcard {
		if err := h.updateCatalog(c, p, names, wildcard, defaults.WildcardAllowlist); err != nil {
			if _, rejected := err.(*accountWriteError); rejected {
				errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
				return
			}
			internalErr(c, err, "update provider catalog failed")
			return
		}
		catalogUpdated = true
	}

	h.cache.Invalidate()
	for _, name := range names {
		if !router.IsWildcardModelName(name) {
			h.flushModelCaches(ctx, name)
		}
	}
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "model:create", "provider", fmt.Sprintf("%d", p.ID), p.Name,
			service.AuditDetail(map[string]any{"batch_sync": true, "upserted": upserted, "skipped": skipped, "catalog_updated": catalogUpdated, "wildcard_enabled": wildcard}))
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"upserted":         upserted,
		"skipped":          skipped,
		"errors":           rowErrors,
		"catalog_updated":  catalogUpdated,
		"wildcard_enabled": wildcard,
	}})
}

// validWildcardPattern accepts an exact model name or a trailing "*" pattern
// (the two forms MatchModelPattern serves).
func validWildcardPattern(p string) bool {
	return p == "*" || (router.IsWildcardModelName(p)) || (!strings.Contains(p, "*") && strings.TrimSpace(p) != "")
}

// upsertMapping creates the mapping or refreshes the mutable columns of the
// live one. Returns 1 when a row was written, 0 when it was skipped.
func (h *ProviderHandler) upsertMapping(ctx context.Context, p *model.Provider, orgID int64, name string, m batchSyncModel, defaults batchSyncDefaults, extraConfig datatypes.JSON) (int, error) {
	providerModel := strings.TrimSpace(m.ProviderModel)
	existing, err := h.modelCRUD.FindByProviderAndName(ctx, p.ID, name)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, err
	}
	if existing != nil {
		if providerModel != "" {
			existing.ProviderModel = providerModel
		}
		if m.InputPrice != nil {
			existing.InputPrice = *m.InputPrice
		}
		if m.OutputPrice != nil {
			existing.OutputPrice = *m.OutputPrice
		}
		if m.MaxContext != nil {
			existing.MaxContext = m.MaxContext
		}
		if m.Modality != "" {
			existing.Modality = m.Modality
		}
		if len(extraConfig) > 0 {
			existing.ExtraConfig = mergeExtraConfig(existing.ExtraConfig, "allowed_extensions", defaults.AllowedExtensions)
		}
		return 1, h.modelCRUD.Update(ctx, existing, orgID)
	}
	pm := strings.TrimSpace(providerModel)
	if pm == "" {
		pm = name
	}
	row := &model.ProviderModel{
		ProviderID: p.ID, ModelName: name, ProviderModel: pm,
		Weight: defaults.Weight, Priority: defaults.Priority,
		InputPrice: derefFloat(m.InputPrice), OutputPrice: derefFloat(m.OutputPrice),
		MaxContext: m.MaxContext, Modality: m.Modality,
		ExtraConfig: extraConfig, RoutingStrategy: "weighted_random", Status: 1,
	}
	if row.Weight == 0 && !router.IsWildcardModelName(name) && name != "*" {
		// A concrete model the admin synced is meant to be routed to; a
		// wildcard row stays a fallback behind exact mappings.
		row.Weight = 100
	}
	if row.Priority <= 0 {
		row.Priority = 1
	}
	if err := h.modelCRUD.Create(ctx, row, orgID); err != nil {
		if errors.Is(err, repository.ErrProviderNotOwned) {
			return 0, errors.New("provider not found")
		}
		return 0, err
	}
	return 1, nil
}

// mergeExtraConfig sets one key of a mapping's extra_config, leaving every
// other key (pricing, overrides, billing flags) untouched.
func mergeExtraConfig(raw datatypes.JSON, key string, value any) datatypes.JSON {
	cfg := map[string]any{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &cfg)
	}
	cfg[key] = value
	out, err := json.Marshal(cfg)
	if err != nil {
		return raw
	}
	return datatypes.JSON(out)
}

func derefFloat(f *float64) float64 {
	if f == nil {
		return 0
	}
	return *f
}

// updateCatalog writes the sync's catalog side into providers.extra_config:
// the synced concrete names join catalog_models, and wildcard passthrough is
// switched on or off with its allowlist. The whole config is re-validated and
// the provider re-applied to the registry.
func (h *ProviderHandler) updateCatalog(c *gin.Context, p *model.Provider, names []string, wildcard bool, allowlist []string) error {
	cfg := map[string]any{}
	if len(p.ExtraConfig) > 0 {
		if err := json.Unmarshal(p.ExtraConfig, &cfg); err != nil {
			return &accountWriteError{http.StatusBadRequest, ErrInvalidRequest, "provider extra_config is not a JSON object"}
		}
	}
	var concrete []string
	for _, n := range names {
		if !router.IsWildcardModelName(n) && n != "*" {
			concrete = append(concrete, n)
		}
	}
	cfg["catalog_models"] = unionStrings(cfg["catalog_models"], concrete)
	if wildcard {
		cfg["wildcard_enabled"] = true
		cfg["wildcard_allowlist"] = unionStrings(cfg["wildcard_allowlist"], allowlist)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	if err := provider.ValidateCommonExtraConfig(p.AdapterType, raw); err != nil {
		return &accountWriteError{http.StatusBadRequest, ErrInvalidRequest, err.Error()}
	}
	p.ExtraConfig = datatypes.JSON(raw)
	if err := h.encryptExtraConfig(p); err != nil {
		return err
	}
	if err := h.repo.Update(c.Request.Context(), p); err != nil {
		return err
	}
	if err := h.syncRegistry(p); err != nil {
		slog.Warn("provider catalog saved but not applied to local registry", "name", p.Name, "error", err)
	}
	if h.OnRegistryChange != nil {
		h.OnRegistryChange("reload", p.Name)
	}
	return nil
}

// unionStrings appends the values of add not already present.
func unionStrings(existing any, add []string) []string {
	var out []string
	seen := map[string]bool{}
	switch v := existing.(type) {
	case []string:
		for _, s := range v {
			if !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	for _, s := range add {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// flushModelCaches drops every cached view of one model name on this node
// and tells the other nodes to do the same.
func (h *ProviderHandler) flushModelCaches(ctx context.Context, name string) {
	if h.cacheSvc != nil {
		h.cacheSvc.FlushByModel(ctx, name)
		h.cacheSvc.InvalidateModelCache(name)
	}
	if h.OnModelChange != nil {
		h.OnModelChange(name)
	}
}
