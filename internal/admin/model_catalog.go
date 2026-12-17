package admin

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"
)

// ModelCatalogHandler serves the model catalog: one record per client-facing
// model name (version, description, lifecycle, tags) across the channels
// that serve it. Reads are scoped like the model list (the organization's
// providers plus the platform-global ones); a write lands on the caller's
// organization's entry, or on the platform entry for the platform admin, so
// two organizations that both map "gpt-4o" describe it each in their own
// words.
type ModelCatalogHandler struct {
	repo     *repository.ModelCatalogRepo
	auditSvc *service.AuditService
}

func NewModelCatalogHandler(repo *repository.ModelCatalogRepo, auditSvc *service.AuditService) *ModelCatalogHandler {
	return &ModelCatalogHandler{repo: repo, auditSvc: auditSvc}
}

// Model catalog statuses: derived from the mappings, never stored.
const (
	catalogStatusEnabled  = "enabled"
	catalogStatusDisabled = "disabled"

	// Where an item's descriptive fields come from.
	catalogSourceNone     = "none"
	catalogSourceOrg      = "org"
	catalogSourcePlatform = "platform"
)

type modelCatalogItem struct {
	ModelName    string   `json:"model_name"`
	DisplayName  string   `json:"display_name"`
	ModelVersion string   `json:"model_version"`
	Description  string   `json:"description"`
	Lifecycle    string   `json:"lifecycle"`
	DeprecatedAt *string  `json:"deprecated_at,omitempty"`
	Tags         []string `json:"tags"`
	// Status is whether the model can serve right now: at least one enabled
	// mapping on an enabled provider.
	Status       string                         `json:"status"`
	Modality     string                         `json:"modality"`
	MappingCount int                            `json:"mapping_count"`
	EnabledCount int                            `json:"enabled_count"`
	Providers    []repository.LiveModelProvider `json:"providers"`
	Source       string                         `json:"source"`
	UpdatedBy    int64                          `json:"updated_by"`
	UpdatedAt    *time.Time                     `json:"updated_at,omitempty"`
}

func catalogTags(raw datatypes.JSON) []string {
	tags := []string{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &tags)
	}
	return tags
}

func catalogItem(lm repository.LiveModel, e *model.ModelCatalogEntry, source string) modelCatalogItem {
	it := modelCatalogItem{
		ModelName: lm.ModelName, Lifecycle: model.CatalogLifecycleGA, Tags: []string{},
		Status: catalogStatusDisabled, Modality: lm.Modality,
		MappingCount: lm.MappingCount, EnabledCount: lm.EnabledCount, Providers: lm.Providers,
		Source: catalogSourceNone,
	}
	if lm.EnabledCount > 0 {
		it.Status = catalogStatusEnabled
	}
	if e != nil {
		it.DisplayName, it.ModelVersion, it.Description = e.DisplayName, e.ModelVersion, e.Description
		it.Lifecycle, it.DeprecatedAt, it.Tags = e.Lifecycle, e.DeprecatedAt, catalogTags(e.Tags)
		it.UpdatedBy, it.UpdatedAt = e.UpdatedBy, &e.UpdatedAt
		it.Source = source
	}
	return it
}

// catalogOwnSource is where the caller's own writes land: an organization's
// entry, or — for the platform admin — the platform entry itself.
func catalogOwnSource(orgID int64) string {
	if orgID == 0 {
		return catalogSourcePlatform
	}
	return catalogSourceOrg
}

// items lists the caller's live models with their catalog record resolved:
// the caller's own entry, else the platform's, else the bare defaults. own
// is the set the caller's writes replace (the platform entry for the
// platform admin, who has nothing above it to fall back to).
func (h *ModelCatalogHandler) items(c *gin.Context) ([]modelCatalogItem, map[string]model.ModelCatalogEntry, map[string]model.ModelCatalogEntry, error) {
	orgID := GetOrgID(c)
	live, err := h.repo.ListLiveModels(c.Request.Context(), orgID)
	if err != nil {
		return nil, nil, nil, err
	}
	own, platform, err := h.repo.Entries(c.Request.Context(), orgID)
	if err != nil {
		return nil, nil, nil, err
	}
	if orgID == 0 {
		own, platform = platform, map[string]model.ModelCatalogEntry{}
	}
	ownSource := catalogOwnSource(orgID)
	items := make([]modelCatalogItem, 0, len(live))
	for _, lm := range live {
		if e, ok := own[lm.ModelName]; ok {
			items = append(items, catalogItem(lm, &e, ownSource))
		} else if e, ok := platform[lm.ModelName]; ok {
			items = append(items, catalogItem(lm, &e, catalogSourcePlatform))
		} else {
			items = append(items, catalogItem(lm, nil, catalogSourceNone))
		}
	}
	return items, own, platform, nil
}

// List: GET /admin/api/model-catalog?q=&lifecycle=&status=
func (h *ModelCatalogHandler) List(c *gin.Context) {
	items, _, _, err := h.items(c)
	if err != nil {
		internalErr(c, err, "list model catalog failed")
		return
	}
	q := strings.ToLower(strings.TrimSpace(c.Query("q")))
	lifecycle, status := c.Query("lifecycle"), c.Query("status")
	out := make([]modelCatalogItem, 0, len(items))
	for _, it := range items {
		if q != "" && !strings.Contains(strings.ToLower(it.ModelName), q) && !strings.Contains(strings.ToLower(it.DisplayName), q) {
			continue
		}
		if lifecycle != "" && it.Lifecycle != lifecycle {
			continue
		}
		if status != "" && it.Status != status {
			continue
		}
		out = append(out, it)
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"items": out, "total": len(out)}})
}

type modelCatalogInput struct {
	DisplayName  string   `json:"display_name"`
	ModelVersion string   `json:"model_version"`
	Description  string   `json:"description"`
	Lifecycle    string   `json:"lifecycle"`
	DeprecatedAt string   `json:"deprecated_at"`
	Tags         []string `json:"tags"`
}

// normalize validates the input and turns it into the stored entry. An empty
// lifecycle is "ga"; a deprecated lifecycle without a date gets today, and
// any other lifecycle drops the date.
func (in *modelCatalogInput) normalize(orgID int64, name string, userID int64, now time.Time) (*model.ModelCatalogEntry, error) {
	in.DisplayName, in.ModelVersion = strings.TrimSpace(in.DisplayName), strings.TrimSpace(in.ModelVersion)
	in.Description = strings.TrimSpace(in.Description)
	if utf8.RuneCountInString(in.DisplayName) > model.MaxCatalogDisplayName {
		return nil, errors.New("display_name is too long")
	}
	if utf8.RuneCountInString(in.ModelVersion) > model.MaxCatalogVersion {
		return nil, errors.New("model_version is too long")
	}
	if utf8.RuneCountInString(in.Description) > model.MaxCatalogDescription {
		return nil, errors.New("description is too long")
	}
	switch in.Lifecycle {
	case "":
		in.Lifecycle = model.CatalogLifecycleGA
	case model.CatalogLifecycleBeta, model.CatalogLifecycleGA, model.CatalogLifecycleDeprecated:
	default:
		return nil, errors.New("lifecycle must be beta, ga or deprecated")
	}
	tags := make([]string, 0, len(in.Tags))
	seen := map[string]bool{}
	for _, t := range in.Tags {
		t = strings.TrimSpace(t)
		if t == "" || seen[t] {
			continue
		}
		if utf8.RuneCountInString(t) > model.MaxCatalogTagLength {
			return nil, errors.New("a tag is too long")
		}
		seen[t] = true
		tags = append(tags, t)
	}
	if len(tags) > model.MaxCatalogTags {
		return nil, errors.New("too many tags")
	}
	var deprecatedAt *string
	if in.Lifecycle == model.CatalogLifecycleDeprecated {
		day := strings.TrimSpace(in.DeprecatedAt)
		if day == "" {
			day = now.Format("2006-01-02")
		}
		if _, err := time.Parse("2006-01-02", day); err != nil {
			return nil, errors.New("deprecated_at must be YYYY-MM-DD")
		}
		deprecatedAt = &day
	}
	tagsJSON, _ := json.Marshal(tags)
	return &model.ModelCatalogEntry{
		OrgID: orgID, ModelName: name,
		DisplayName: in.DisplayName, ModelVersion: in.ModelVersion, Description: in.Description,
		Lifecycle: in.Lifecycle, DeprecatedAt: deprecatedAt, Tags: datatypes.JSON(tagsJSON),
		UpdatedBy: userID, CreatedAt: now, UpdatedAt: now,
	}, nil
}

func catalogAuditDetail(v any) datatypes.JSON {
	b, _ := json.Marshal(v)
	return datatypes.JSON(b)
}

// Update: PUT /admin/api/model-catalog/:name — replaces the caller's entry
// for the model wholesale. The model must be live in the caller's scope:
// the catalog describes what is served, it cannot register a model that no
// channel provides.
func (h *ModelCatalogHandler) Update(c *gin.Context) {
	name := strings.TrimSpace(c.Param("name"))
	var in modelCatalogInput
	if err := c.ShouldBindJSON(&in); err != nil {
		h.fail(c, "model_catalog:update", name, "invalid_request")
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	items, own, platform, err := h.items(c)
	if err != nil {
		internalErr(c, err, "read model catalog failed")
		return
	}
	var current *modelCatalogItem
	for i := range items {
		if items[i].ModelName == name {
			current = &items[i]
		}
	}
	if current == nil {
		h.fail(c, "model_catalog:update", name, "not_found")
		errorResp(c, http.StatusNotFound, "model_not_found", "model is not served by any channel in your scope")
		return
	}
	orgID := GetOrgID(c)
	entry, err := in.normalize(orgID, name, GetUserID(c), time.Now())
	if err != nil {
		h.fail(c, "model_catalog:update", name, "invalid_request")
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	ownSource := catalogOwnSource(orgID)
	var before any
	if e, ok := own[name]; ok {
		before = catalogItem(repository.LiveModel{ModelName: name}, &e, ownSource)
	} else if e, ok := platform[name]; ok {
		before = catalogItem(repository.LiveModel{ModelName: name}, &e, catalogSourcePlatform)
	} else {
		before = nil
	}
	if err := h.repo.Upsert(c.Request.Context(), entry); err != nil {
		h.fail(c, "model_catalog:update", name, "update_failed")
		internalErr(c, err, "update model catalog failed")
		return
	}
	item := catalogItem(repository.LiveModel{ModelName: name, MappingCount: current.MappingCount, EnabledCount: current.EnabledCount, Modality: current.Modality, Providers: current.Providers}, entry, ownSource)
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "model_catalog:update", "model", name, name, catalogAuditDetail(map[string]any{"before": before, "after": item}))
	}
	c.JSON(http.StatusOK, gin.H{"data": item})
}

// Delete: DELETE /admin/api/model-catalog/:name — removes the caller's own
// entry (the platform admin's is the platform entry), so the platform's
// shows through again for an organization, or the defaults.
func (h *ModelCatalogHandler) Delete(c *gin.Context) {
	name := strings.TrimSpace(c.Param("name"))
	items, own, platform, err := h.items(c)
	if err != nil {
		internalErr(c, err, "read model catalog failed")
		return
	}
	live := false
	for i := range items {
		if items[i].ModelName == name {
			live = true
		}
	}
	if !live {
		h.fail(c, "model_catalog:delete", name, "not_found")
		errorResp(c, http.StatusNotFound, "model_not_found", "model is not served by any channel in your scope")
		return
	}
	if _, ok := own[name]; !ok {
		// Nothing of one's own to remove: the item shows the platform's
		// entry or the defaults, both of which the organization keeps.
		h.fail(c, "model_catalog:delete", name, "not_found")
		errorResp(c, http.StatusNotFound, "model_not_found", "no catalog entry of your own for this model")
		return
	}
	before := own[name]
	n, err := h.repo.Delete(c.Request.Context(), GetOrgID(c), name)
	if err != nil {
		h.fail(c, "model_catalog:delete", name, "update_failed")
		internalErr(c, err, "delete model catalog entry failed")
		return
	}
	if n == 0 {
		errorResp(c, http.StatusNotFound, "model_not_found", "no catalog entry of your own for this model")
		return
	}
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "model_catalog:delete", "model", name, name, catalogAuditDetail(map[string]any{"before": before, "fallback": catalogPlatformLabel(platform, name)}))
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"deleted": n}})
}

func catalogPlatformLabel(platform map[string]model.ModelCatalogEntry, name string) string {
	if _, ok := platform[name]; ok {
		return "platform"
	}
	return "none"
}

func (h *ModelCatalogHandler) fail(c *gin.Context, action, name, reason string) {
	if h.auditSvc != nil {
		h.auditSvc.LogFailure(c, action, "model", name, name, service.AuditDetail(map[string]any{"reason": reason}))
	}
}
