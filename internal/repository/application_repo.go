package repository

import (
	"context"
	"errors"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

var ErrApplicationNotFound = errors.New("application not found")

type ApplicationRepo struct {
	db *gorm.DB
}

func NewApplicationRepo(db *gorm.DB) *ApplicationRepo {
	return &ApplicationRepo{db: db}
}

func (r *ApplicationRepo) Create(ctx context.Context, a *model.Application) error {
	return r.db.WithContext(ctx).Create(a).Error
}

// GetByID returns an undeleted row.
func (r *ApplicationRepo) GetByID(ctx context.Context, id int64) (*model.Application, error) {
	var a model.Application
	if err := r.db.WithContext(ctx).First(&a, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrApplicationNotFound
		}
		return nil, err
	}
	return &a, nil
}

// ListByIDs also returns deleted rows: usage rows keep pointing at an
// application after its deletion and still need its name.
func (r *ApplicationRepo) ListByIDs(ctx context.Context, ids []int64) ([]model.Application, error) {
	var rows []model.Application
	if len(ids) == 0 {
		return rows, nil
	}
	err := r.db.WithContext(ctx).Unscoped().Where("id IN ?", ids).Find(&rows).Error
	return rows, err
}

// List returns every status. projectID 0 means no project filter, orgID 0
// means no organization filter.
func (r *ApplicationRepo) List(ctx context.Context, orgID, projectID int64) ([]model.Application, error) {
	rows := make([]model.Application, 0)
	q := r.db.WithContext(ctx).Model(&model.Application{})
	if orgID != 0 {
		q = q.Where("org_id = ?", orgID)
	}
	if projectID != 0 {
		q = q.Where("project_id = ?", projectID)
	}
	err := q.Order("created_at DESC, id DESC").Find(&rows).Error
	return rows, err
}

func (r *ApplicationRepo) Update(ctx context.Context, a *model.Application) error {
	return r.db.WithContext(ctx).Save(a).Error
}

func (r *ApplicationRepo) Delete(ctx context.Context, id int64) error {
	return r.db.WithContext(ctx).Delete(&model.Application{}, id).Error
}

// CountKeys returns how many undeleted API keys are tagged with the
// application.
func (r *ApplicationRepo) CountKeys(ctx context.Context, id int64) (int64, error) {
	var n int64
	err := r.db.WithContext(ctx).Model(&model.APIKey{}).Where("application_id = ?", id).Count(&n).Error
	return n, err
}
