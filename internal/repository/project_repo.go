package repository

import (
	"context"
	"errors"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

var ErrProjectNotFound = errors.New("project not found")

type ProjectRepo struct {
	db *gorm.DB
}

func NewProjectRepo(db *gorm.DB) *ProjectRepo {
	return &ProjectRepo{db: db}
}

func (r *ProjectRepo) Create(ctx context.Context, p *model.Project) error {
	return r.db.WithContext(ctx).Create(p).Error
}

// GetByID returns an undeleted row.
func (r *ProjectRepo) GetByID(ctx context.Context, id int64) (*model.Project, error) {
	var p model.Project
	if err := r.db.WithContext(ctx).First(&p, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrProjectNotFound
		}
		return nil, err
	}
	return &p, nil
}

// ListByIDs also returns deleted rows: usage rows keep pointing at a project
// after its deletion and still need its name.
func (r *ProjectRepo) ListByIDs(ctx context.Context, ids []int64) ([]model.Project, error) {
	var rows []model.Project
	if len(ids) == 0 {
		return rows, nil
	}
	err := r.db.WithContext(ctx).Unscoped().Where("id IN ?", ids).Find(&rows).Error
	return rows, err
}

// List returns every status. orgID 0 means no organization filter.
func (r *ProjectRepo) List(ctx context.Context, orgID int64) ([]model.Project, error) {
	rows := make([]model.Project, 0)
	q := r.db.WithContext(ctx).Model(&model.Project{})
	if orgID != 0 {
		q = q.Where("org_id = ?", orgID)
	}
	err := q.Order("created_at DESC, id DESC").Find(&rows).Error
	return rows, err
}

func (r *ProjectRepo) Update(ctx context.Context, p *model.Project) error {
	return r.db.WithContext(ctx).Save(p).Error
}

func (r *ProjectRepo) Delete(ctx context.Context, id int64) error {
	return r.db.WithContext(ctx).Delete(&model.Project{}, id).Error
}

// CountKeys returns how many undeleted API keys are filed under the project.
func (r *ProjectRepo) CountKeys(ctx context.Context, id int64) (int64, error) {
	var n int64
	err := r.db.WithContext(ctx).Model(&model.APIKey{}).Where("project_id = ?", id).Count(&n).Error
	return n, err
}

// CountApplications returns how many undeleted applications belong to the
// project.
func (r *ProjectRepo) CountApplications(ctx context.Context, id int64) (int64, error) {
	var n int64
	err := r.db.WithContext(ctx).Model(&model.Application{}).Where("project_id = ?", id).Count(&n).Error
	return n, err
}
