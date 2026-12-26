package handler

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type ModelsHandler struct {
	db *gorm.DB
}

func NewModelsHandler(db *gorm.DB) *ModelsHandler {
	return &ModelsHandler{db: db}
}

func (h *ModelsHandler) ListModels(c *gin.Context) {
	// Listing models asks no model anything: like every other request that
	// reaches no upstream, it does not consume the key's call limit.
	c.Set("skip_call_count", true)
	var rows []struct {
		ModelName string
		Modality  string
	}
	query := h.db.Table("provider_models").
		Joins("JOIN providers ON providers.id = provider_models.provider_id AND providers.deleted_at IS NULL").
		Where("provider_models.status = 1 AND provider_models.deleted_at IS NULL AND providers.status = 1")
	if orgID := c.GetInt64("org_id"); orgID != 0 {
		query = query.Where("providers.org_id = ? OR providers.org_id IS NULL", orgID)
	}
	query.Distinct("model_name, modality").
		Select("model_name, modality").
		Scan(&rows)

	// Fold per name: a single distinct explicit modality surfaces; mixed or
	// none stays "" (unclassified — mixed same-name mappings are a
	// misconfiguration the fold deliberately does not paper over).
	modalityByName := map[string]string{}
	names := make([]string, 0, len(rows))
	seen := map[string]bool{}
	for _, r := range rows {
		// A name containing "*" is a wildcard routing rule (design §6), not a
		// model: listing it would hand clients a literal "*" id. What such a
		// rule may serve is published through the provider's catalog below.
		if strings.Contains(r.ModelName, "*") {
			continue
		}
		if !seen[r.ModelName] {
			seen[r.ModelName] = true
			names = append(names, r.ModelName)
			modalityByName[r.ModelName] = r.Modality
		} else if modalityByName[r.ModelName] != r.Modality {
			modalityByName[r.ModelName] = "\x00mixed"
		}
	}
	names = append(names, h.wildcardCatalog(c, seen)...)

	// A model-restricted key must not see the whole catalog (audit #16): the
	// route allowlist never covered /v1/models, so this listing was where such
	// a key learned every model it was never granted. Entries may be patterns
	// ("glm-*"), the same ones RequireModel enforces.
	var allowList []string
	if key := middleware.GetAPIKeyFromContext(c); key != nil && len(key.AllowedModels) > 0 {
		var allowed []string
		if json.Unmarshal(key.AllowedModels, &allowed) == nil && len(allowed) > 0 {
			allowList = allowed
		}
	}
	modelVisible := func(name string) bool {
		for _, p := range allowList {
			if router.MatchModelPattern(p, name) {
				return true
			}
		}
		return false
	}

	models := make([]gin.H, 0, len(names))
	for _, name := range names {
		if allowList != nil && !modelVisible(name) {
			continue
		}
		modality := modalityByName[name]
		if modality == "\x00mixed" {
			modality = ""
		}
		models = append(models, gin.H{
			"id":       name,
			"object":   "model",
			"created":  time.Now().Unix(),
			"owned_by": "crosslink",
			// P3: endpoint family hint for client-side filtering; "" =
			// unclassified. Additive — existing clients ignore it.
			"modality": modality,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"object": "list",
		"data":   models,
	})
}

// wildcardCatalog lists the models a wildcard-enabled plan pool provider
// publishes in its extra_config: catalog_models plus the concrete names of
// wildcard_allowlist. They have no mapping row — a wildcard rule serves them
// by pattern — so nothing else would list them for the client's model picker.
func (h *ModelsHandler) wildcardCatalog(c *gin.Context, seen map[string]bool) []string {
	var rows []struct {
		ExtraConfig datatypes.JSON
	}
	query := h.db.Table("providers").
		Where("providers.status = 1 AND providers.deleted_at IS NULL")
	if orgID := c.GetInt64("org_id"); orgID != 0 {
		query = query.Where("providers.org_id = ? OR providers.org_id IS NULL", orgID)
	}
	if err := query.Select("extra_config").Scan(&rows).Error; err != nil {
		return nil
	}
	var out []string
	publish := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, r := range rows {
		pc := provider.ParsePlanConfig(r.ExtraConfig)
		if !pc.WildcardEnabled {
			continue
		}
		for _, name := range pc.CatalogModels {
			publish(name)
		}
		for _, entry := range pc.WildcardAllowlist {
			if !router.IsWildcardModelName(entry) {
				publish(entry)
			}
		}
	}
	sort.Strings(out)
	return out
}
