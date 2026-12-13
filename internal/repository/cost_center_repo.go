package repository

import (
	"context"
	"errors"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

var ErrCostCenterNotFound = errors.New("cost center not found")

type CostCenterRepo struct {
	db *gorm.DB
}

func NewCostCenterRepo(db *gorm.DB) *CostCenterRepo {
	return &CostCenterRepo{db: db}
}

func (r *CostCenterRepo) Create(ctx context.Context, cc *model.CostCenter) error {
	return r.db.WithContext(ctx).Create(cc).Error
}

// GetByID returns an undeleted row.
func (r *CostCenterRepo) GetByID(ctx context.Context, id int64) (*model.CostCenter, error) {
	var cc model.CostCenter
	if err := r.db.WithContext(ctx).First(&cc, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrCostCenterNotFound
		}
		return nil, err
	}
	return &cc, nil
}

// ListByIDs also returns deleted rows: usage rows keep pointing at a cost
// center after its deletion and still need its name.
func (r *CostCenterRepo) ListByIDs(ctx context.Context, ids []int64) ([]model.CostCenter, error) {
	var rows []model.CostCenter
	if len(ids) == 0 {
		return rows, nil
	}
	err := r.db.WithContext(ctx).Unscoped().Where("id IN ?", ids).Find(&rows).Error
	return rows, err
}

// List returns every status. orgID 0 means no organization filter.
func (r *CostCenterRepo) List(ctx context.Context, orgID int64) ([]model.CostCenter, error) {
	rows := make([]model.CostCenter, 0)
	q := r.db.WithContext(ctx).Model(&model.CostCenter{})
	if orgID != 0 {
		q = q.Where("org_id = ?", orgID)
	}
	err := q.Order("created_at DESC, id DESC").Find(&rows).Error
	return rows, err
}

func (r *CostCenterRepo) Update(ctx context.Context, cc *model.CostCenter) error {
	return r.db.WithContext(ctx).Save(cc).Error
}

func (r *CostCenterRepo) Delete(ctx context.Context, id int64) error {
	return r.db.WithContext(ctx).Delete(&model.CostCenter{}, id).Error
}

// DeleteDetachingTeams clears the cost center on every undeleted team that
// bills to it and deletes the cost center, in one transaction: no team can be
// left pointing at a deleted cost center, or lose its cost center to a delete
// that then failed. It reports how many teams were detached.
func (r *CostCenterRepo) DeleteDetachingTeams(ctx context.Context, id int64) (int64, error) {
	var detached int64
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&model.Team{}).Where("cost_center_id = ?", id).Update("cost_center_id", nil)
		if res.Error != nil {
			return res.Error
		}
		detached = res.RowsAffected
		return tx.Delete(&model.CostCenter{}, id).Error
	})
	return detached, err
}
