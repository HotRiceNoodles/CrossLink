package handler

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/crosslink/internal/middleware"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type ModelsHandler struct {
	db *gorm.DB
}

func NewModelsHandler(db *gorm.DB) *ModelsHandler {
	return &ModelsHandler{db: db}
}

func (h *ModelsHandler) ListModels(c *gin.Context) {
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
		if !seen[r.ModelName] {
			seen[r.ModelName] = true
			names = append(names, r.ModelName)
			modalityByName[r.ModelName] = r.Modality
		} else if modalityByName[r.ModelName] != r.Modality {
			modalityByName[r.ModelName] = "\x00mixed"
		}
	}

	// A model-restricted key must not see the whole catalog (audit #16): the
	// route allowlist never covered /v1/models, so this listing was where such
	// a key learned every model it was never granted.
	var allowList map[string]bool
	if key := middleware.GetAPIKeyFromContext(c); key != nil && len(key.AllowedModels) > 0 {
		var allowed []string
		if json.Unmarshal(key.AllowedModels, &allowed) == nil && len(allowed) > 0 {
			allowList = make(map[string]bool, len(allowed))
			for _, name := range allowed {
				allowList[name] = true
			}
		}
	}

	models := make([]gin.H, 0, len(names))
	for _, name := range names {
		if allowList != nil && !allowList[name] {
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
