package repository

import (
	"context"
	"sort"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ModelCatalogRepo reads the live model names behind the catalog and stores
// their descriptive entries (migration 000136).
type ModelCatalogRepo struct {
	db *gorm.DB
}

func NewModelCatalogRepo(db *gorm.DB) *ModelCatalogRepo {
	return &ModelCatalogRepo{db: db}
}

// LiveModel is one client-facing model name with the channels that serve it.
type LiveModel struct {
	ModelName string
	// MappingCount counts the live mappings; EnabledCount those that can
	// serve right now (mapping and provider both enabled).
	MappingCount int
	EnabledCount int
	Modality     string
	Providers    []LiveModelProvider
}

type LiveModelProvider struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

// ListLiveModels groups the live mappings by model name, scoped the way the
// model list is: an organization sees its own providers' models plus the
// platform-global ones (providers.org_id IS NULL); orgID 0 sees everything.
// Wildcard mappings ("*") are not models. The grouping is done here, not in
// SQL: the mapping table is small and the aggregate stays portable.
func (r *ModelCatalogRepo) ListLiveModels(ctx context.Context, orgID int64) ([]LiveModel, error) {
	var rows []struct {
		ModelName      string
		MappingStatus  int16
		Modality       string
		ProviderID     int64
		ProviderName   string
		ProviderStatus int16
	}
	q := r.db.WithContext(ctx).Model(&model.ProviderModel{}).
		Select("provider_models.model_name, provider_models.status AS mapping_status, provider_models.modality, " +
			"providers.id AS provider_id, providers.name AS provider_name, providers.status AS provider_status").
		Joins("JOIN providers ON providers.id = provider_models.provider_id").
		Where("providers.deleted_at IS NULL AND provider_models.model_name <> '*'")
	if orgID != 0 {
		q = q.Where("providers.org_id = ? OR providers.org_id IS NULL", orgID)
	}
	if err := q.Scan(&rows).Error; err != nil {
		return nil, err
	}
	byName := make(map[string]*LiveModel)
	for _, row := range rows {
		lm := byName[row.ModelName]
		if lm == nil {
			lm = &LiveModel{ModelName: row.ModelName}
			byName[row.ModelName] = lm
		}
		lm.MappingCount++
		if row.Modality != "" {
			lm.Modality = row.Modality
		}
		if row.MappingStatus == 1 && row.ProviderStatus == 1 {
			lm.EnabledCount++
		}
		lm.Providers = append(lm.Providers, LiveModelProvider{
			ID: row.ProviderID, Name: row.ProviderName, Enabled: row.MappingStatus == 1 && row.ProviderStatus == 1,
		})
	}
	out := make([]LiveModel, 0, len(byName))
	for _, lm := range byName {
		sort.SliceStable(lm.Providers, func(i, j int) bool { return lm.Providers[i].ID < lm.Providers[j].ID })
		out = append(out, *lm)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ModelName < out[j].ModelName })
	return out, nil
}

// Entries returns the catalog entries by model name for the two levels an
// organization reads: its own and the platform's (org 0).
func (r *ModelCatalogRepo) Entries(ctx context.Context, orgID int64) (own, platform map[string]model.ModelCatalogEntry, err error) {
	var rows []model.ModelCatalogEntry
	if err = r.db.WithContext(ctx).Where("org_id IN (?, 0)", orgID).Find(&rows).Error; err != nil {
		return nil, nil, err
	}
	own, platform = make(map[string]model.ModelCatalogEntry), make(map[string]model.ModelCatalogEntry)
	for _, e := range rows {
		e.DeprecatedAt = model.DayOnly(e.DeprecatedAt)
		if e.OrgID == 0 {
			platform[e.ModelName] = e
		} else {
			own[e.ModelName] = e
		}
	}
	return own, platform, nil
}

// Upsert replaces the entry of (org, model name) wholesale: the descriptive
// fields are one record, an absent field means "cleared". The conflict target
// is spelled out because the platform entry has a zero org_id, which Save
// would mistake for a new row.
func (r *ModelCatalogRepo) Upsert(ctx context.Context, e *model.ModelCatalogEntry) error {
	return r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "org_id"}, {Name: "model_name"}},
		DoUpdates: clause.AssignmentColumns([]string{"display_name", "model_version", "description", "lifecycle", "deprecated_at", "tags", "updated_by", "updated_at"}),
	}).Create(e).Error
}

// Delete removes the organization's own entry, so the platform's (if any)
// shows through again. Returns the number of rows removed.
func (r *ModelCatalogRepo) Delete(ctx context.Context, orgID int64, modelName string) (int64, error) {
	res := r.db.WithContext(ctx).Delete(&model.ModelCatalogEntry{}, "org_id = ? AND model_name = ?", orgID, modelName)
	return res.RowsAffected, res.Error
}
