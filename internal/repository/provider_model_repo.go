package repository

import (
	"context"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

type ProviderModelRepo struct {
	db *gorm.DB
}

func NewProviderModelRepo(db *gorm.DB) *ProviderModelRepo {
	return &ProviderModelRepo{db: db}
}

func (r *ProviderModelRepo) FindByModelName(ctx context.Context, modelName string, orgID int64) ([]model.ProviderModel, error) {
	var models []model.ProviderModel
	q := r.db.WithContext(ctx).
		Joins("Provider").
		Where("provider_models.model_name = ? AND provider_models.status = 1", modelName)
	if orgID != 0 {
		q = q.Where("\"Provider\".org_id = ? OR \"Provider\".org_id IS NULL", orgID)
	}
	err := q.Order("provider_models.weight DESC, provider_models.priority ASC").
		Find(&models).Error
	if err != nil {
		return nil, err
	}
	return models, nil
}

// FindByModelNameAnyStatus is FindByModelName without the status filter. The
// capability runtime view uses it to tell a member that has no mapping from
// one whose mappings are all switched off; routing itself only wants active.
func (r *ProviderModelRepo) FindByModelNameAnyStatus(ctx context.Context, modelName string, orgID int64) ([]model.ProviderModel, error) {
	var models []model.ProviderModel
	q := r.db.WithContext(ctx).
		Joins("Provider").
		Where("provider_models.model_name = ?", modelName)
	if orgID != 0 {
		q = q.Where("\"Provider\".org_id = ? OR \"Provider\".org_id IS NULL", orgID)
	}
	err := q.Order("provider_models.weight DESC, provider_models.priority ASC").
		Find(&models).Error
	if err != nil {
		return nil, err
	}
	return models, nil
}

// FindWildcardMappings returns the org's enabled mappings whose model_name is
// a wildcard pattern ("*" or a trailing-star prefix such as "glm-*"), in
// weight / priority order. Model names have no other use for "*", so a
// contains-star match is exact enough; the resolver does the pattern match
// itself (router.MatchModelPattern) and checks the provider's opt-in.
func (r *ProviderModelRepo) FindWildcardMappings(ctx context.Context, orgID int64) ([]model.ProviderModel, error) {
	var models []model.ProviderModel
	q := r.db.WithContext(ctx).
		Joins("Provider").
		Where("provider_models.status = 1 AND provider_models.model_name LIKE '%*'")
	if orgID != 0 {
		q = q.Where("\"Provider\".org_id = ? OR \"Provider\".org_id IS NULL", orgID)
	}
	err := q.Order("provider_models.weight DESC, provider_models.priority ASC").
		Find(&models).Error
	if err != nil {
		return nil, err
	}
	return models, nil
}
