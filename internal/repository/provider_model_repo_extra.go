package repository

import (
	"context"
	"errors"

	"github.com/crosslink/internal/model"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type ProviderModelCRUDRepo struct {
	db *gorm.DB
}

func NewProviderModelCRUDRepo(db *gorm.DB) *ProviderModelCRUDRepo {
	return &ProviderModelCRUDRepo{db: db}
}

func (r *ProviderModelCRUDRepo) List(ctx context.Context, orgID int64) ([]model.ProviderModel, error) {
	var models []model.ProviderModel
	q := r.db.WithContext(ctx).Preload("Provider").Order("created_at DESC")
	if orgID != 0 {
		// Reads stay lenient on purpose: platform-global providers
		// (org_id IS NULL) are part of every tenant's catalog.
		q = q.Joins("JOIN providers ON providers.id = provider_models.provider_id").
			Where("providers.org_id = ? OR providers.org_id IS NULL", orgID)
	}
	err := q.Find(&models).Error
	return models, err
}

// The write paths are stricter than the reads: a tenant must never change
// what every other tenant routes through, so a mapping on a platform-global
// provider is readable by all and writable by the platform only.
var (
	// ErrProviderNotOwned is returned by Create: the target provider does not
	// belong to the calling org.
	ErrProviderNotOwned = errors.New("provider not found or not accessible")
	// ErrProviderModelNotOwned is returned by Update/Delete: the mapping's
	// provider does not belong to the calling org.
	ErrProviderModelNotOwned = errors.New("provider model not found or not accessible")
)

func (r *ProviderModelCRUDRepo) Create(ctx context.Context, m *model.ProviderModel, orgID int64) error {
	if orgID != 0 {
		var count int64
		r.db.WithContext(ctx).Model(&model.Provider{}).
			Where("id = ? AND org_id = ?", m.ProviderID, orgID).
			Count(&count)
		if count == 0 {
			return ErrProviderNotOwned
		}
	}
	return r.db.WithContext(ctx).Create(m).Error
}

func (r *ProviderModelCRUDRepo) Update(ctx context.Context, m *model.ProviderModel, orgID int64) error {
	if orgID != 0 {
		// The caller fetched m under the lenient read scope, which also admits
		// platform-global mappings — re-check ownership before writing back.
		var count int64
		r.db.WithContext(ctx).Model(&model.ProviderModel{}).
			Joins("JOIN providers ON providers.id = provider_models.provider_id").
			Where("provider_models.id = ? AND providers.org_id = ?", m.ID, orgID).
			Count(&count)
		if count == 0 {
			return ErrProviderModelNotOwned
		}
	}
	return r.db.WithContext(ctx).Save(m).Error
}

func (r *ProviderModelCRUDRepo) Delete(ctx context.Context, id int64, orgID int64) error {
	if orgID != 0 {
		var count int64
		r.db.WithContext(ctx).Model(&model.ProviderModel{}).
			Joins("JOIN providers ON providers.id = provider_models.provider_id").
			Where("provider_models.id = ? AND providers.org_id = ?", id, orgID).
			Count(&count)
		if count == 0 {
			return ErrProviderModelNotOwned
		}
	}
	return r.db.WithContext(ctx).Delete(&model.ProviderModel{}, id).Error
}

func (r *ProviderModelCRUDRepo) FirstByProviderID(ctx context.Context, providerID int64) (*model.ProviderModel, error) {
	var m model.ProviderModel
	if err := r.db.WithContext(ctx).Where("provider_id = ? AND status = 1", providerID).First(&m).Error; err != nil {
		return nil, err
	}
	return &m, nil
}

func (r *ProviderModelCRUDRepo) GetByID(ctx context.Context, id int64, orgID int64) (*model.ProviderModel, error) {
	var m model.ProviderModel
	q := r.db.WithContext(ctx).Preload("Provider")
	if orgID != 0 {
		q = q.Joins("JOIN providers ON providers.id = provider_models.provider_id").
			Where("providers.org_id = ? OR providers.org_id IS NULL", orgID)
	}
	if err := q.First(&m, id).Error; err != nil {
		return nil, err
	}
	return &m, nil
}

func (r *ProviderModelCRUDRepo) ListByProviderID(ctx context.Context, providerID int64) ([]model.ProviderModel, error) {
	var models []model.ProviderModel
	err := r.db.WithContext(ctx).
		Where("provider_id = ? AND status = 1", providerID).
		Order("model_name ASC").
		Find(&models).Error
	return models, err
}

func (r *ProviderModelCRUDRepo) CountByProviderID(ctx context.Context, providerID int64) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).Model(&model.ProviderModel{}).Where("provider_id = ?", providerID).Count(&count).Error
	return count, err
}

// FindByProviderAndName returns the LIVE mapping row for (providerID,
// modelName) — soft-deleted rows excluded. Used by the admin Create handler's
// duplicate check (G3): a DB unique index cannot express "unique among live
// rows" portably across dialects with gorm soft delete, so the
// check is a pre-create query instead.
func (r *ProviderModelCRUDRepo) FindByProviderAndName(ctx context.Context, providerID int64, modelName string) (*model.ProviderModel, error) {
	var m model.ProviderModel
	if err := r.db.WithContext(ctx).
		Where("provider_id = ? AND model_name = ?", providerID, modelName).
		First(&m).Error; err != nil {
		return nil, err
	}
	return &m, nil
}

// GetProvider returns the provider row a mapping belongs to (org-scoped when
// orgID != 0) — used by the model-write validation path (supports_responses
// capability check).
func (r *ProviderModelCRUDRepo) GetProvider(ctx context.Context, providerID, orgID int64) (*model.Provider, error) {
	var p model.Provider
	q := r.db.WithContext(ctx)
	if orgID != 0 {
		q = q.Where("org_id = ? OR org_id IS NULL", orgID)
	}
	if err := q.First(&p, providerID).Error; err != nil {
		return nil, err
	}
	return &p, nil
}

// HealthProbePair is one chat target of the health prober (000141 design §5):
// an enabled text mapping on an enabled provider, with the provider row bits
// the probe needs. APIKey may be an enc:// reference — the prober resolves it
// like the circuit prober does. ExtraConfig rides along so the prober can
// re-check the plan-pool opt-in with the production parser; neither field is
// serialized anywhere.
type HealthProbePair struct {
	ProviderName string         `json:"-"`
	Model        string         `json:"-"`
	APIKey       string         `json:"-"`
	ExtraConfig  datatypes.JSON `json:"-"`
}

// ListHealthProbePairs returns up to limit probe pairs starting at offset
// (deterministic id order, so a larger set is covered by rotating the offset),
// ONE per channel model — not per mapping: several public models (chat,
// chat-fast, summary ...) may point at the same provider model, and to the
// upstream they are the same request, so probing each would multiply the
// spend by the fan-in. The oldest mapping of a (provider, provider_model)
// stands in for its group. Wildcard patterns ("*" or a prefix pattern) and
// non-text modalities never probe; plan-pool providers are excluded by the
// raw extra_config shape every write path produces (the prober re-checks the
// survivors with provider.PlanEnabled, so a hand-edited row can only cost one
// skipped pass, never a pool probe).
func (r *ProviderModelCRUDRepo) ListHealthProbePairs(ctx context.Context, limit, offset int) ([]HealthProbePair, error) {
	if limit <= 0 {
		return nil, nil
	}
	eligible := r.db.WithContext(ctx).
		Model(&model.ProviderModel{}).
		Select("MIN(provider_models.id) AS id").
		Where("provider_models.status = 1").
		Where("provider_models.modality IN ('', 'text')").
		Where("provider_models.model_name NOT LIKE '%*%'").
		Group("provider_models.provider_id, provider_models.provider_model")
	var rows []HealthProbePair
	q := r.db.WithContext(ctx).
		Table("(?) AS picked", eligible).
		Select("providers.name AS provider_name, provider_models.provider_model AS model, providers.api_key AS api_key, providers.extra_config AS extra_config").
		Joins("JOIN provider_models ON provider_models.id = picked.id").
		Joins("JOIN providers ON providers.id = provider_models.provider_id").
		Where("providers.status = 1").
		Order("provider_models.id").
		Offset(offset).
		Limit(limit)
	// providers.extra_config is JSONB on PostgreSQL: COALESCE with '' is a
	// cast error there, and jsonb prints a key with a space after its colon —
	// which the LIKE pattern written for the text SQLite stores never matches.
	// Each dialect gets the predicate it can evaluate.
	if r.db.Name() == "postgres" {
		q = q.Where("COALESCE(providers.extra_config ->> 'plan_mode', '') <> 'true'")
	} else {
		q = q.Where("COALESCE(providers.extra_config, '') NOT LIKE '%\"plan_mode\":true%'")
	}
	err := q.Scan(&rows).Error
	return rows, err
}
