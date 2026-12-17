package repository

import (
	"context"
	"time"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ProviderAccountAllocationRepo persists the plan pool's directed allocations
// (migration 000140): which organization, team or project an account is
// allocated to, and that subject's monthly share of it. Org scoping follows
// the account's provider — callers resolve the provider first and address
// allocations by (providerID, accountID).
type ProviderAccountAllocationRepo struct {
	db *gorm.DB
}

func NewProviderAccountAllocationRepo(db *gorm.DB) *ProviderAccountAllocationRepo {
	return &ProviderAccountAllocationRepo{db: db}
}

func allocationUnique() []clause.Column {
	return []clause.Column{{Name: "account_id"}, {Name: "scope"}, {Name: "target_id"}}
}

// ListByAccounts returns the allocations of the given accounts, grouped by
// account (which allocation applies to a caller is decided in memory —
// model.ProviderAccountAllocation.Matches picks the most specific one).
func (r *ProviderAccountAllocationRepo) ListByAccounts(ctx context.Context, accountIDs []int64) ([]model.ProviderAccountAllocation, error) {
	if len(accountIDs) == 0 {
		return nil, nil
	}
	var rows []model.ProviderAccountAllocation
	err := r.db.WithContext(ctx).
		Where("account_id IN ?", accountIDs).
		Order("account_id ASC").Order("id ASC").
		Find(&rows).Error
	if err != nil && !r.db.Migrator().HasTable(&model.ProviderAccountAllocation{}) {
		// Migration 000140 has not run on this database: nothing is directed
		// and no account is reserved, which is what an empty table says.
		return nil, nil
	}
	return rows, err
}

// ListByAccount returns one account's allocations.
func (r *ProviderAccountAllocationRepo) ListByAccount(ctx context.Context, accountID int64) ([]model.ProviderAccountAllocation, error) {
	return r.ListByAccounts(ctx, []int64{accountID})
}

// GetByID returns one allocation; the caller has already checked that it
// belongs to the account it addressed.
func (r *ProviderAccountAllocationRepo) GetByID(ctx context.Context, id int64) (*model.ProviderAccountAllocation, error) {
	var row model.ProviderAccountAllocation
	if err := r.db.WithContext(ctx).First(&row, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// Upsert creates the allocation or, when the subject already has one on this
// account, replaces its limits — a subject has at most one allocation per
// account.
func (r *ProviderAccountAllocationRepo) Upsert(ctx context.Context, a *model.ProviderAccountAllocation) (*model.ProviderAccountAllocation, error) {
	now := time.Now().UTC()
	a.UpdatedAt = now
	err := r.db.WithContext(ctx).
		Clauses(clause.OnConflict{
			Columns: allocationUnique(),
			DoUpdates: clause.AssignmentColumns([]string{
				"limit_monthly_requests", "limit_monthly_tokens", "created_by", "updated_at",
			}),
		}).
		Create(a).Error
	if err != nil {
		return nil, err
	}
	var row model.ProviderAccountAllocation
	if err := r.db.WithContext(ctx).
		Where("account_id = ? AND scope = ? AND target_id = ?", a.AccountID, a.Scope, a.TargetID).
		First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// Delete removes one allocation of one account and reports whether it existed.
func (r *ProviderAccountAllocationRepo) Delete(ctx context.Context, accountID, id int64) (bool, error) {
	res := r.db.WithContext(ctx).
		Where("id = ? AND account_id = ?", id, accountID).
		Delete(&model.ProviderAccountAllocation{})
	return res.RowsAffected > 0, res.Error
}

// DeleteByAccount removes every allocation of one account, for when the
// account itself is deleted.
func (r *ProviderAccountAllocationRepo) DeleteByAccount(ctx context.Context, accountID int64) error {
	return r.db.WithContext(ctx).
		Where("account_id = ?", accountID).
		Delete(&model.ProviderAccountAllocation{}).Error
}
